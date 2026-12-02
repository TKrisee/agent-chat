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

	type entry struct {
		id, name string
		busy     bool
		fence    workerDispatchState
	}
	workers, err := querySlice(tx, `SELECT a.id,a.name,`+workerDispatchFences+`,
		EXISTS(SELECT 1 FROM jobs w WHERE w.agent_id=a.id AND w.kind='work' AND w.status IN ('pending','submitted','running'))
		FROM agents a WHERE a.project_id=? AND a.role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id)
		ORDER BY a.name,a.id`, func(rows *sql.Rows) (entry, error) {
		var w entry
		err := rows.Scan(&w.id, &w.name, &w.fence.bound, &w.fence.uncertain, &w.fence.reviewPending, &w.busy)
		return w, err
	}, j.Project)
	if err != nil {
		return "", false, err
	}
	var available, unavailable []string
	for _, w := range workers {
		label := w.name + " (" + w.id + ")"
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
	guidance := "\nWorkers eligible for new independent assignments at claim: " + eligible
	if len(unavailable) != 0 {
		guidance += "\nUnavailable for new work: " + strings.Join(unavailable, "; ")
	}
	guidance += "\nUse an eligible worker with no existing work for immediate dispatch when possible. A worker with queued or running work may receive independent assignments, but do not assume immediate capacity. Do not select unavailable workers, replay uncertain work, or move their workspace. If needed, use an authorized staffing action or wait for existing outcomes."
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
	const roster = "\nRegistered project workers: "
	before, rest, found := strings.Cut(j.Request.Instructions, roster)
	if !found {
		return j.Request.Instructions + guidance, true, nil
	}
	_, tail, newline := strings.Cut(rest, "\n")
	if newline {
		guidance += "\n" + tail
	}
	return before + guidance, true, nil
}
