package service

import (
	"database/sql"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// reportPOProgress records a nonterminal note in the PO-to-Root room.
func (s *Service) reportPOProgress(tx *sql.Tx, j job, po agent, action runtimeapi.Action, completedInResult, heldInResult bool) error {
	if po.Role != "po" || j.Task == "" || (j.Kind != "assignment" && j.Kind != "review" && j.Kind != "po_continue" && j.Kind != "po_followup" && j.Kind != "approval_approved") || (action.Project != "" && action.Project != j.Project) || (action.Recipient != "" && action.Recipient != root) || action.Title != "" || action.Task != "" || action.ReplyTo != "" || strings.TrimSpace(action.Body) == "" {
		return fmt.Errorf("%w: progress note outside PO task scope", errWorkflow)
	}
	if j.Kind == "approval_approved" {
		ok, err := approvedDecisionForJob(tx, j.ID, j.Task, j.Project, po.ID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: approved decision source unavailable", errWorkflow)
		}
	}
	var valid int
	if err := tx.QueryRow(`SELECT count(*) FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=? JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND (t.status IN ('assigned','review','accepted') OR (t.status='completed' AND ?) OR (t.status='blocked' AND ?)) AND p.stopped=0`, po.ID, j.Task, j.Project, po.ID, completedInResult, heldInResult).Scan(&valid); err != nil {
		return err
	}
	if valid != 1 {
		return fmt.Errorf("%w: progress task unavailable", errWorkflow)
	}
	body := action.Body
	id, err := outputMessage(tx, po, root, j, body, nil)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, id); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO po_explicit_progress(message_id) VALUES(?)`, id)
	return err
}
