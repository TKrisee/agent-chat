package service

import (
	"database/sql"
	"fmt"

	"agentchat/src/internal/runtimeapi"
)

func poDecisionAssigned(tx *sql.Tx, task string) (bool, error) {
	var decision bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_decision_assignments WHERE task_id=?)", task).Scan(&decision)
	return decision, err
}

func validatePODecisionResult(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if j.Task == "" || j.Request.Role != "po" {
		return nil
	}
	decision, err := poDecisionAssigned(tx, j.Task)
	if err != nil || !decision {
		return err
	}
	if len(files) != 0 || len(result.Attachments) != 0 {
		return fmt.Errorf("%w: a decision-only assignment cannot submit files", errWorkflow)
	}
	for _, action := range result.Actions {
		switch action.Type {
		case "report":
			if len(result.Actions) != 1 {
				return fmt.Errorf("%w: a decision-only final report must be standalone", errWorkflow)
			}
		case "request_approval", "report_progress", "hold_task":
		default:
			return fmt.Errorf("%w: a decision-only assignment cannot plan, dispatch, or deliver project work", errWorkflow)
		}
	}
	return nil
}

func finishPODecision(tx *sql.Tx, j job, a agent) error {
	switch j.Kind {
	case "assignment", "po_followup", "po_continue", "approval_approved":
	default:
		return fmt.Errorf("%w: this turn cannot complete a decision-only assignment", errWorkflow)
	}
	current, err := projectPlanCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current {
		return fmt.Errorf("%w: decision assignment authority is no longer current", errWorkflow)
	}
	var unsettled bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE task_id=? AND id<>?
  AND status IN ('pending','submitted','running','uncertain'))`, j.Task, j.ID).Scan(&unsettled); err != nil {
		return err
	}
	if unsettled {
		return fmt.Errorf("%w: decision assignment has unsettled work", errWorkflow)
	}
	return moveTask(tx, j, "assigned", "completed", a.ID, a.ID)
}
