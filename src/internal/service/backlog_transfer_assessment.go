package service

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// The anchor keeps the exhaustion audit separate from the clean planner that
// supplies authority. Each exact eligible child and destination is offered once.
func recordBacklogTransferAssessmentAnchor(tx *sql.Tx, snapshot, failed string) error {
	_, err := tx.Exec(`INSERT INTO backlog_transfer_assessments(snapshot_id,failed_job_id,plan_job_id)
		SELECT b.id,failed.id,plan.id
		FROM backlog_snapshots b JOIN backlog_plan_turns turn ON turn.snapshot_id=b.id
		JOIN jobs plan ON plan.source_id=turn.source_id AND plan.kind='po_backlog_plan'
			AND plan.project_id=b.project_id AND plan.agent_id=b.po_id AND plan.task_id IS NULL
			AND plan.status='completed' AND plan.result IS NOT NULL AND COALESCE(plan.diagnostic,'')=''
		JOIN jobs failed ON failed.id=? AND failed.kind='po_followup'
			AND failed.task_id=b.parent_id AND failed.project_id=b.project_id AND failed.agent_id=b.po_id
		WHERE b.id=? AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id IN (plan.id,failed.id))
		ORDER BY turn.first_ordinal LIMIT 1 ON CONFLICT(snapshot_id) DO NOTHING`, failed, snapshot)
	return err
}

func (s *Service) scheduleBacklogTransferAssessment(tx *sql.Tx, snapshot string) error {
	if err := adoptLegacyBacklogTransferTurn(tx, snapshot, ""); err != nil {
		return err
	}
	var trigger, project, parent, po, assignment string
	err := tx.QueryRow(`SELECT COALESCE((SELECT prior.id FROM backlog_transfer_turns completed JOIN jobs prior ON prior.source_id=completed.source_id
			WHERE completed.snapshot_id=b.id AND prior.status='completed' ORDER BY prior.rowid DESC LIMIT 1),a.failed_job_id),
			b.project_id,b.parent_id,b.po_id,b.assignment_id
		FROM backlog_transfer_assessments a JOIN backlog_snapshots b ON b.id=a.snapshot_id
		JOIN jobs failed ON failed.id=a.failed_job_id AND failed.status='completed' AND failed.result IS NOT NULL
		WHERE b.id=?
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=b.parent_id
			AND other.status IN ('pending','submitted','running','uncertain'))`, snapshot).
		Scan(&trigger, &project, &parent, &po, &assignment)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !current {
		return err
	}
	availability, err := backlogTransferAvailability(tx, snapshot, po, project, parent)
	if err != nil || len(availability.children) == 0 {
		return err
	}
	if len(availability.pairs) == 0 {
		return backlogTransferWaitNotice(tx, snapshot, project, availability)
	}
	a, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	source := newID()
	const instructions = "Assess newly eligible alternatives for the saved backlog. Only transfer a specifically offered, never-started child to a qualified eligible worker who can perform its exact existing brief in a fresh workspace. Preserve dependencies, accepted reports, prior attempts and every uncertain workspace. If no offered worker has the capability, return no actions and state the missing capability. Do not queue new tasks, retry uncertain work, or copy a previous proposal."
	if err = addMessage(tx, source, "service", po, "system", instructions, project, parent); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,2,'assigned',?)`, source, trigger, assignment); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO backlog_transfer_turns(source_id,snapshot_id,trigger_id) VALUES(?,?,?)`, source, snapshot, trigger); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE backlog_transfer_assessments SET source_id=? WHERE snapshot_id=? AND source_id IS NULL`, source, snapshot); err != nil {
		return err
	}
	return s.enqueue(tx, a, project, parent, source, "po_followup", instructions)
}

func backlogTransferAssessmentBound(tx *sql.Tx, source string) (bool, error) {
	var bound bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_transfer_turns WHERE source_id=?)`, source).Scan(&bound)
	return bound, err
}

func (s *Service) applyBacklogTransferAssessment(tx *sql.Tx, j job, po agent, result runtimeapi.Result, files []attachmentData) (bool, error) {
	if bound, err := backlogTransferAssessmentBound(tx, j.Source); err != nil || !bound {
		return bound, err
	}
	current, err := acceptedBacklogFollowupCurrent(tx, j, po)
	if err != nil {
		return true, err
	}
	if !current || len(files) != 0 || len(result.Attachments) != 0 {
		return true, workItemPlanning("snapshot transfer assessment authority or output scope changed")
	}
	for _, action := range result.Actions {
		if action.Type != runtimeapi.TransferSnapshotWorkAction {
			return true, workItemPlanning("snapshot transfer assessment permits only transfer of an offered never-started child")
		}
		var offered bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_transfer_offered_pairs pair
			JOIN jobs old ON old.id=pair.child_job_id AND old.task_id=?
			WHERE pair.source_id=? AND pair.destination_id=?)`, action.Task, j.Source, action.Recipient).Scan(&offered); err != nil {
			return true, err
		}
		if !offered {
			return true, workItemPlanning("snapshot transfer requires a child and destination offered in this assessment")
		}
		if err := s.transferSnapshotWork(tx, j, po, action); err != nil {
			return true, err
		}
	}
	if len(result.Actions) == 0 {
		var snapshot string
		if err := tx.QueryRow(`SELECT snapshot_id FROM backlog_transfer_turns WHERE source_id=?`, j.Source).Scan(&snapshot); err != nil {
			return true, err
		}
		availability, err := backlogTransferAvailability(tx, snapshot, po.ID, j.Project, j.Task)
		if err != nil {
			return true, err
		}
		if len(availability.children) == 0 || len(availability.pairs) != 0 {
			return true, nil
		}
		return true, backlogTransferWaitNotice(tx, snapshot, j.Project, availability)
	}
	return true, nil
}

type backlogTransferPair struct {
	child  snapshotTransferCandidate
	worker snapshotTransferDestination
}

type backlogTransferOffer struct {
	children         []snapshotTransferCandidate
	pairs            []backlogTransferPair
	destinationCount int
}

func backlogTransferAvailability(tx *sql.Tx, snapshot, po, project, parent string) (backlogTransferOffer, error) {
	var offer backlogTransferOffer
	children, err := snapshotTransferCandidates(tx, po, project, parent)
	if err != nil || len(children) == 0 {
		return offer, err
	}
	offer.children = children
	workers, err := snapshotTransferDestinations(tx, project)
	if err != nil || len(workers) == 0 {
		return offer, err
	}
	offer.destinationCount = len(workers)
	type identity struct{ job, worker string }
	previous, err := querySlice(tx, `SELECT child_job_id,destination_id FROM backlog_transfer_offered_pairs WHERE snapshot_id=?`, func(rows *sql.Rows) (identity, error) {
		var pair identity
		err := rows.Scan(&pair.job, &pair.worker)
		return pair, err
	}, snapshot)
	if err != nil {
		return offer, err
	}
	seen := make(map[identity]bool, len(previous))
	for _, pair := range previous {
		seen[pair] = true
	}
	for _, child := range children {
		for _, worker := range workers {
			if child.Worker != worker.ID && !seen[identity{child.Job, worker.ID}] {
				offer.pairs = append(offer.pairs, backlogTransferPair{child, worker})
			}
		}
	}
	return offer, nil
}

func backlogTransferWaitNotice(tx *sql.Tx, snapshot, project string, offer backlogTransferOffer) error {
	if len(offer.children) == 0 {
		return nil
	}
	reason := "No alternate worker is currently eligible for these never-started assignments."
	if offer.destinationCount > 0 {
		reason = "The current alternate workers have already been offered for these never-started assignments. No further assessment is queued without a new eligible alternative."
	}
	var details []string
	for _, child := range offer.children {
		details = append(details, fmt.Sprintf("%s (task %s) remains queued with %s (%s), who is fenced by uncertain job %s.",
			child.Issue, child.Child, child.WorkerName, child.Worker, child.Fence))
	}
	text := reason + "\n" + strings.Join(details, "\n")
	key := fmt.Sprintf("backlog-transfer-wait:%s:%x", snapshot, sha256.Sum256([]byte(text)))
	return workflowNotice(tx, project, key, text)
}

// Reserve only pairs actually presented at the first claim. A stale empty
// offer sends no model turn and leaves all unseen pairs available for later.
func (s *Service) prepareBacklogTransferClaim(tx *sql.Tx, j job) (string, bool, bool, error) {
	if err := adoptLegacyBacklogTransferTurn(tx, "", j.Source); err != nil {
		return "", false, false, err
	}
	var snapshot string
	err := tx.QueryRow(`SELECT snapshot_id FROM backlog_transfer_turns WHERE source_id=?`, j.Source).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", true, false, err
	}
	var attempted bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, j.ID).Scan(&attempted); err != nil || attempted {
		return "", true, false, err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return "", true, false, err
	}
	current, err := acceptedBacklogFollowupCurrent(tx, j, po)
	if err != nil {
		return "", true, false, err
	}
	var availability backlogTransferOffer
	if current {
		availability, err = backlogTransferAvailability(tx, snapshot, po.ID, j.Project, j.Task)
		if err != nil {
			return "", true, false, err
		}
	}
	if len(availability.pairs) == 0 {
		const diagnostic = "No new eligible snapshot transfer could be offered at claim. No action was taken."
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status='pending'`, diagnostic, j.ID); err != nil {
			return "", true, false, err
		}
		if _, err := tx.Exec(`UPDATE job_timing SET settled_at=? WHERE job_id=? AND settled_at IS NULL`, now(), j.ID); err != nil {
			return "", true, false, err
		}
		return "", true, true, backlogTransferWaitNotice(tx, snapshot, j.Project, availability)
	}
	var instructions strings.Builder
	instructions.WriteString(j.Request.Instructions)
	instructions.WriteString("\nOnly these newly offered child and destination pairs may be transferred:")
	lastChild := ""
	for _, pair := range availability.pairs {
		if _, err := tx.Exec(`INSERT INTO backlog_transfer_offered_pairs(snapshot_id,child_job_id,destination_id,source_id) VALUES(?,?,?,?)`, snapshot, pair.child.Job, pair.worker.ID, j.Source); err != nil {
			return "", true, false, err
		}
		if pair.child.Job != lastChild {
			fmt.Fprintf(&instructions, "\n- %s child %s (current owner %s, fencing job %s). Exact saved brief: %s",
				pair.child.Issue, pair.child.Child, pair.child.WorkerName, pair.child.Fence, strconv.Quote(pair.child.Brief))
			lastChild = pair.child.Job
		}
		fmt.Fprintf(&instructions, "\n  Destination %s (%s)", pair.worker.Name, pair.worker.ID)
	}
	return instructions.String(), true, false, nil
}
