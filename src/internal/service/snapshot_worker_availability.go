package service

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// workerDispatchFences is shared by the offer and the work-item commit path.
const workerDispatchFences = `EXISTS(SELECT 1 FROM one_shot_workers once WHERE once.agent_id=a.id AND once.child_task_id IS NOT NULL),
	EXISTS(SELECT 1 FROM jobs w WHERE w.agent_id=a.id AND w.kind='work' AND w.status='uncertain'),
	EXISTS(SELECT 1 FROM workspace_receipt_recoveries r JOIN jobs old ON old.id=r.job_id
		JOIN tasks t ON t.id=old.task_id WHERE old.agent_id=a.id AND t.status<>'completed')`

type workerDispatchState struct {
	bound, uncertain, reviewPending bool
}

func (s workerDispatchState) fenceReason() string {
	switch {
	case s.bound:
		return "one-shot worker already has its work item"
	case s.uncertain:
		return "uncertain work outcome"
	case s.reviewPending:
		return "recovered receipt awaiting PO acceptance"
	default:
		return ""
	}
}

// A first claim refreshes the offer before a native request identity exists.
// The queue/apply paths still enforce their own current authority and fences.
func refreshSnapshotWorkerOffer(tx *sql.Tx, j job) (string, bool, error) {
	if j.Kind != "po_followup" || !j.Request.ParentPlanning || j.Request.ReportOnly ||
		j.Request.ChildReceiptOnly || j.Request.ChildHoldReview || j.Request.ParentHoldProgressReview {
		return "", false, nil
	}
	var attempted bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, j.ID).Scan(&attempted); err != nil || attempted {
		return "", false, err
	}
	current, err := readPOFollowup(tx, j.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	a, err := getAgent(tx, j.Agent)
	if err != nil {
		return "", false, err
	}
	authorized, err := backlogFollowupAssignmentCurrent(tx, a, j.Project, j.Task, j.Source, "", current)
	if err != nil || !authorized {
		return "", false, err
	}

	guidance, err := snapshotWorkerRoster(tx, j.Project)
	if err != nil {
		return "", false, err
	}
	if runtimeapi.SnapshotTransferAllowed(j.Request) {
		destinations, err := snapshotTransferDestinations(tx, j.Project)
		if err != nil {
			return "", false, err
		}
		if len(destinations) != 0 {
			children, err := snapshotTransferCandidates(tx, j.Agent, j.Project, j.Task)
			if err != nil {
				return "", false, err
			}
			if len(children) != 0 {
				guidance += "\nExisting snapshot work eligible for transfer before its first start:"
				for _, child := range children {
					guidance += "\n- " + child.Issue + ": child " + child.Child + ", current owner " + child.WorkerName + " (" + child.Worker + "), queued job " + child.Job
					brief := child.Brief
					if len(brief) > 800 {
						brief = strings.ToValidUTF8(brief[:800], "") + "…"
					}
					guidance += "; original brief (quoted context): " + strconv.Quote(brief)
				}
				guidance += "\nEligible transfer destinations:"
				for _, worker := range destinations {
					guidance += "\n- " + worker.Name + " (" + worker.ID + ")"
				}
				guidance += "\nWhen the instructions for this turn allow it, use transfer_snapshot_work with project " + j.Project + ", the exact listed child ID in task, and a listed destination worker ID in recipient. Leave other action fields empty. This preserves the accepted plan row, brief and dependencies. Do not duplicate the child with queue_work_item."
			}
		}
	}
	return withSnapshotWorkerRoster(j.Request.Instructions, guidance), true, nil
}

const snapshotRosterHeading = "\nWorkers eligible for new independent assignments at claim: "

func snapshotWorkerRoster(tx *sql.Tx, project string) (string, error) {
	type entry struct {
		id, name, priorTitle string
		busy                 bool
		fence                workerDispatchState
	}
	workers, err := querySlice(tx, `SELECT a.id,a.name,`+workerDispatchFences+`,
		EXISTS(SELECT 1 FROM jobs w WHERE w.agent_id=a.id AND w.kind='work' AND w.status IN ('pending','submitted','running')),
		COALESCE((SELECT t.title FROM jobs w JOIN tasks t ON t.id=w.task_id WHERE w.agent_id=a.id AND w.project_id=a.project_id
			AND w.kind='work' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id)
			ORDER BY w.rowid DESC LIMIT 1),'')
		FROM agents a WHERE a.project_id=? AND a.role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id)
		ORDER BY a.name,a.id LIMIT 65`, func(rows *sql.Rows) (entry, error) {
		var w entry
		err := rows.Scan(&w.id, &w.name, &w.fence.bound, &w.fence.uncertain, &w.fence.reviewPending, &w.busy, &w.priorTitle)
		return w, err
	}, project)
	if err != nil {
		return "", err
	}
	var available, unavailable []string
	for _, w := range workers[:min(64, len(workers))] {
		label := snapshotQuote(w.name, 100) + " (" + w.id + ")"
		if w.priorTitle != "" {
			label += " latest recorded work " + snapshotQuote(w.priorTitle, 130)
		}
		if reason := w.fence.fenceReason(); reason != "" {
			unavailable = append(unavailable, label+" — "+reason)
			continue
		}
		if w.busy {
			label += " — existing work queued or running"
		}
		available = append(available, label)
	}
	eligible := "none"
	if len(available) != 0 {
		eligible = strings.Join(available, "; ")
	}
	guidance := snapshotRosterHeading + eligible
	if len(unavailable) != 0 {
		guidance += "\nUnavailable for new work: " + strings.Join(unavailable, "; ")
	}
	guidance += "\nUse an eligible worker with no existing work for immediate dispatch when possible. A worker with queued or running work may receive independent assignments, but do not assume immediate capacity. Do not select unavailable workers, replay uncertain work, or move their workspace. Use existing registered workers for responsibilities they already cover. Appoint a worker only if a distinct responsibility remains unstaffed under the current assignment."
	if len(workers) > 64 {
		guidance += "\nAdditional workers are omitted from this bounded roster."
	}
	return guidance, nil
}

func withSnapshotWorkerRoster(instructions, guidance string) string {
	const roster = "\nRegistered project workers: "
	before, rest, found := strings.Cut(instructions, roster)
	if !found {
		return instructions + guidance
	}
	_, tail, newline := strings.Cut(rest, "\n")
	if newline {
		guidance += "\n" + tail
	}
	return before + guidance
}
