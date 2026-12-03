package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func poDecisionAssigned(tx *sql.Tx, task string) (bool, error) {
	var decision bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_decision_assignments WHERE task_id=?)", task).Scan(&decision)
	return decision, err
}

func pinPODecisionRequest(tx *sql.Tx, req *runtimeapi.Request, source string) error {
	var assignment string
	err := tx.QueryRow(`SELECT d.assignment_id FROM po_decision_assignments x
        JOIN direct_root_assignments d ON d.task_id=x.task_id
        JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
        JOIN tasks t ON t.id=d.task_id AND t.project_id=p.id AND t.owner_id=d.po_id AND t.status='assigned'
        WHERE d.task_id=? AND d.project_id=? AND d.po_id=?`,
		req.TaskID, req.ProjectID, req.AgentID).Scan(&assignment)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && req.Kind == "assignment" && source != assignment) {
		return fmt.Errorf("%w: decision assignment binding changed", errWorkflow)
	}
	if err != nil {
		return err
	}
	if req.Kind == "approval_approved" || req.Kind == "approval_denied" {
		var exact bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM approval_origins x
            JOIN approvals a ON a.id=x.approval_id AND a.task_id=x.parent_task_id AND a.requested_by=x.po_id
            JOIN jobs requester ON requester.id=x.requester_job_id AND requester.task_id=x.parent_task_id
                AND requester.agent_id=x.po_id AND requester.project_id=a.project_id AND requester.status='completed'
            JOIN messages m ON m.id=x.decision_id AND m.sender='operator' AND m.role='operator' AND m.recipient=x.po_id
                AND m.project_id=a.project_id AND m.task_id=a.task_id AND m.room_id=?
            WHERE x.decision_id=? AND x.parent_task_id=? AND x.po_id=? AND a.project_id=? AND a.status=?)`,
			directRoom(operator, req.AgentID), source, req.TaskID, req.AgentID, req.ProjectID,
			strings.TrimPrefix(req.Kind, "approval_")).Scan(&exact); err != nil {
			return err
		}
		if !exact {
			return fmt.Errorf("%w: decision callback does not match the recorded operator choice", errWorkflow)
		}
	}
	req.Context, err = querySlice(tx, `SELECT id,sender,role,text FROM messages
        WHERE (id IN (?,?) OR id=(SELECT note_id FROM po_followups WHERE source_id=? AND ?='po_followup'))
          AND project_id=? AND task_id=? AND recipient=? ORDER BY seq`,
		func(rows *sql.Rows) (runtimeapi.Message, error) {
			var m runtimeapi.Message
			err := rows.Scan(&m.ID, &m.Sender, &m.Role, &m.Text)
			return m, err
		}, assignment, source, source, req.Kind, req.ProjectID, req.TaskID, req.AgentID)
	if err != nil {
		return err
	}
	req.PODecisionAssignment = true
	req.ModelSelection = false
	req.POApprovalDenialAck = req.Kind == "approval_denied"
	req.Instructions = "Consider the pinned decision evidence."
	return nil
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
	if !j.Request.PODecisionAssignment && (runtimeapi.PODecisionTurn(j.Kind) || len(result.Actions) != 0) {
		return fmt.Errorf("%w: decision turn was not bound to the typed assignment", errWorkflow)
	}
	if len(result.Actions) > 1 {
		return fmt.Errorf("%w: a decision-only action must be standalone", errWorkflow)
	}
	for _, action := range result.Actions {
		if !j.Request.PODecisionActionAllowed(action.Type) || len(action.DependsOn) != 0 ||
			action.Task != "" || action.ReplyTo != "" || len(action.ReferenceIDs) != 0 {
			return fmt.Errorf("%w: a decision-only assignment cannot plan, dispatch, or deliver project work", errWorkflow)
		}
		current, err := projectPlanCurrent(tx, j)
		if err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("%w: decision assignment authority is no longer current", errWorkflow)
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
