package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const emptyProductionCorrectionTable = "po_empty_production_corrections"
const emptyProductionRootClass = "production-report:"

var invalidEmptyProductionReport = fmt.Errorf("%w: a completion report alone cannot finish this production assignment; dispatch authorized work, send Root a progress report, or record the precise hold or operator decision needed", errWorkflow)

func emptyProductionReportOrigin(tx *sql.Tx, j job) (bool, error) {
	if (j.Kind != "assignment" && j.Kind != "approval_approved") || j.Request.Role != "po" || j.Request.PODecisionAssignment ||
		j.Request.IsolatedDirectAssignment {
		return false, nil
	}
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_root_assignments d
    JOIN tasks t ON t.id=d.task_id AND t.project_id=d.project_id AND t.status='assigned'
    WHERE d.task_id=? AND d.project_id=? AND d.po_id=? AND (
      (?='assignment' AND d.assignment_id=?)
      OR (?='approval_approved' AND EXISTS(SELECT 1 FROM approval_origins o
        JOIN approvals a ON a.id=o.approval_id AND a.status='approved' AND a.project_id=d.project_id
        WHERE o.parent_task_id=d.task_id AND o.po_id=d.po_id AND o.decision_id=?)))
    AND NOT EXISTS(SELECT 1 FROM po_decision_assignments x WHERE x.task_id=t.id)
    AND NOT EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=t.id)
    AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.parent_task_id=t.id OR i.child_task_id=t.id)
    AND NOT EXISTS(SELECT 1 FROM po_assignment_plan_rows row JOIN po_assignment_plans plan ON plan.job_id=row.plan_job_id
      WHERE plan.parent_task_id=t.id AND row.item_key<>'')
    AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
    AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending'))`,
		j.Task, j.Project, j.Agent, j.Kind, j.Source, j.Kind, j.Source).Scan(&eligible)
	return eligible, err
}

func emptyProductionCorrectionCurrent(tx *sql.Tx, j job) (bound, current bool, err error) {
	if j.Kind != "po_followup" {
		return false, false, nil
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_empty_production_corrections WHERE source_id=?),
    EXISTS(SELECT 1 FROM po_empty_production_corrections c
     JOIN jobs origin ON origin.id=c.rejected_job_id AND origin.kind IN ('assignment','approval_approved') AND origin.status='completed' AND origin.diagnostic=?
     JOIN po_followups f ON f.source_id=c.source_id AND f.trigger_id=origin.id
     JOIN direct_root_assignments d ON d.task_id=origin.task_id AND d.project_id=origin.project_id
       AND d.po_id=origin.agent_id AND d.assignment_id=f.assignment_id
     WHERE c.source_id=? AND origin.task_id=? AND origin.project_id=? AND origin.agent_id=?
     AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=origin.task_id AND other.id<>? AND
       (other.rowid>origin.rowid OR other.status IN ('pending','submitted','running','uncertain'))))`,
		j.Source, invalidEmptyProductionReport.Error(), j.Source, j.Task, j.Project, j.Agent, j.ID).Scan(&bound, &current)
	if err != nil || !current {
		return
	}
	current, err = projectPlanCurrent(tx, j)
	return
}

func (s *Service) handleEmptyProductionCorrection(tx *sql.Tx, j job, invalid error, payload []byte, rolledBack bool) (bool, error) {
	if j.Request.Role != "po" || (j.Kind != "assignment" && j.Kind != "approval_approved" && j.Kind != "po_followup") {
		return false, nil
	}
	first := j.Kind != "po_followup" && errors.Is(invalid, invalidEmptyProductionReport)
	var bound, current bool
	var err error
	if first {
		current, err = projectPlanCurrent(tx, j)
		if err == nil && current {
			err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM jobs other JOIN jobs failed ON failed.id=?
     WHERE other.task_id=failed.task_id AND other.id<>failed.id
      AND (other.rowid>failed.rowid OR other.status IN ('pending','submitted','running','uncertain')))`, j.ID).Scan(&current)
		}
	} else {
		bound, current, err = emptyProductionCorrectionCurrent(tx, j)
	}
	if err != nil || (!first && !bound) {
		return false, err
	}

	queued := false
	if current && first && rolledBack {
		po, err := getAgent(tx, j.Agent)
		if err != nil {
			return true, err
		}
		// Capture the currently applying assignment before settling its rejected result.
		if err = s.poFollowThrough(tx, j, po, runtimeapi.Result{}, invalidEmptyProductionReport.Error()); err != nil {
			return true, err
		}
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_empty_production_corrections WHERE rejected_job_id=?)", j.ID).Scan(&queued); err != nil {
			return true, err
		}
	}
	if _, err = tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, invalid.Error(), j.ID); err != nil {
		return true, err
	}
	switch {
	case !current:
		return true, workflowNotice(tx, j.Project, "empty-production-stale:"+j.ID, "The production report or correction was rejected. Assignment authority changed or another turn owns the next step. No proposed action was applied.")
	case queued:
		return true, workflowNotice(tx, j.Project, "empty-production-correction:"+j.ID, "The production report did not complete the task. The project owner has one correction turn to choose a valid next step.")
	case rolledBack:
		return true, s.wakeRootForEmptyProductionReport(tx, j)
	default:
		return true, nil
	}

}

func (s *Service) wakeRootForEmptyProductionReport(tx *sql.Tx, j job) error {
	key := correctionPreapplyRootKey(emptyProductionRootClass + j.ID)
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?)", key).Scan(&exists); err != nil || exists {
		return err
	}
	source := newID()
	facts := fmt.Sprintf("The app rejected a production completion report or its one-time correction (job %s, task %s) before apply. No proposed actions were applied. No project completion was recorded. No further automatic correction is queued.", j.ID, j.Task)
	if err := addMessage(tx, source, "service", root, "system", facts, j.Project, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO task_internal_wakes(source_id) VALUES(?)", source); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)", key, source, j.Project); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.enqueue(tx, manager, j.Project, "", source, "task_blocked",
		facts+" Tell the operator what happened in text only. Describe the missing worker completion evidence and the ordinary routes: separately authorized worker production or a progress or decision report. Do not claim a route is currently available, infer any private details, request approval, dispatch, retry, or replay.")
}

func deliverEmptyProductionRootReport(tx *sql.Tx, a agent, j job, body, failed string) error {
	if j.Task != "" || strings.TrimSpace(body) == "" {
		return nil
	}
	key := correctionPreapplyReportKey(emptyProductionRootClass + failed)
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs active
  JOIN workflow_notices wake ON wake.message_id=active.source_id AND wake.event_key=? AND wake.project_id=active.project_id
  JOIN jobs failed ON failed.id=? AND failed.project_id=active.project_id AND failed.status='completed'
  WHERE active.id=? AND active.agent_id='root' AND active.kind='task_blocked' AND active.task_id IS NULL
   AND active.status IN ('submitted','running')
   AND (failed.diagnostic=? OR EXISTS(SELECT 1 FROM po_empty_production_corrections c WHERE c.source_id=failed.source_id))
   AND NOT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?))`,
		correctionPreapplyRootKey(emptyProductionRootClass+failed), failed, j.ID, invalidEmptyProductionReport.Error(), key).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	message, err := outputMessage(tx, a, operator, j, strings.TrimSpace(body), nil)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)", key, message, j.Project)
	return err
}
