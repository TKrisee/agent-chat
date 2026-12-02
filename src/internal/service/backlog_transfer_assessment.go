package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

// The anchor keeps the exhaustion audit separate from the clean planner that
// supplies authority. A snapshot gets one final, transfer-only decision.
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
	var failed, project, parent, po, assignment string
	err := tx.QueryRow(`SELECT a.failed_job_id,b.project_id,b.parent_id,b.po_id,b.assignment_id
		FROM backlog_transfer_assessments a JOIN backlog_snapshots b ON b.id=a.snapshot_id
		JOIN jobs failed ON failed.id=a.failed_job_id AND failed.status='completed' AND failed.result IS NOT NULL
		WHERE b.id=? AND a.source_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=b.parent_id
			AND other.status IN ('pending','submitted','running','uncertain'))`, snapshot).
		Scan(&failed, &project, &parent, &po, &assignment)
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
	candidates, err := snapshotTransferCandidates(tx, po, project, parent)
	if err != nil || len(candidates) == 0 {
		return err
	}
	destinations, err := snapshotTransferDestinations(tx, project)
	if err != nil || len(destinations) == 0 {
		return err
	}
	a, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	source := newID()
	const instructions = "Make one final transfer decision for the saved backlog. Only transfer a specifically offered, never-started child to a qualified eligible worker who can perform its exact existing brief in a fresh workspace. Preserve dependencies, accepted reports, prior attempts and every uncertain workspace. If no offered worker has the capability, return no actions and state the missing capability. Do not queue new tasks, retry uncertain work, or copy a previous proposal."
	if err = addMessage(tx, source, "service", po, "system", instructions, project, parent); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,2,'assigned',?)`, source, failed, assignment); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE backlog_transfer_assessments SET source_id=? WHERE snapshot_id=? AND source_id IS NULL`, source, snapshot); err != nil {
		return err
	}
	return s.enqueue(tx, a, project, parent, source, "po_followup", instructions)
}

func backlogTransferAssessmentBound(tx *sql.Tx, source string) (bool, error) {
	var bound bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_transfer_assessments WHERE source_id=?)`, source).Scan(&bound)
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
		if err := s.transferSnapshotWork(tx, j, po, action); err != nil {
			return true, err
		}
	}
	if len(result.Actions) == 0 {
		return true, workflowNotice(tx, j.Project, "backlog-transfer-assessment-ended:"+j.ID,
			"The project owner selected no eligible work transfers. Independently eligible work from the saved backlog can continue.")
	}
	return true, nil
}
