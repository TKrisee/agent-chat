package service

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// deliverApproval uses the explicitly operator-addressed approval fields only.
// The receipt and message are committed together with the approval.
func deliverApproval(tx *sql.Tx, id, project, task, title, body string) error {
	return deliverApprovalWithAttachments(tx, id, project, task, title, body, nil)
}

// attachmentIDs must already be authorized for this approval by the caller.
func deliverApprovalWithAttachments(tx *sql.Tx, id, project, task, title, body string, attachmentIDs []string) error {
	return deliverApprovalMessage(tx, id, project, task, "The project owner requests your decision", title, body, attachmentIDs)
}

func deliverRootApproval(tx *sql.Tx, id, project, task, title, body string, attachmentIDs []string) error {
	return deliverApprovalMessage(tx, id, project, task, "Root requests your decision", title, body, attachmentIDs)
}

func deliverApprovalMessage(tx *sql.Tx, id, project, task, author, title, body string, attachmentIDs []string) error {
	var existing string
	err := tx.QueryRow(`SELECT message_id FROM approval_deliveries WHERE approval_id=?`, id).Scan(&existing)
	if err == nil {
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	// No unlinked historic message proves which approval it represents.
	existing = newID()
	text := fmt.Sprintf("%s: %s\n\n%s", author, title, body)
	if err := addMessage(tx, existing, root, operator, "root", text, project, task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO approval_deliveries(approval_id,message_id) VALUES(?,?)`, id, existing); err != nil {
		return err
	}
	for _, attachmentID := range attachmentIDs {
		if _, err := tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?) ON CONFLICT(message_id,attachment_id) DO NOTHING`, existing, attachmentID); err != nil {
			return err
		}
	}
	return nil
}

func deliverPendingApprovals(tx *sql.Tx) error {
	rows, err := querySlice(tx, `SELECT a.id,COALESCE(a.project_id,''),COALESCE(a.task_id,''),a.title,a.body,a.requested_by FROM approvals a JOIN agents requester ON requester.id=a.requested_by
		WHERE a.status='pending' AND ((requester.id='root' AND requester.role='root') OR requester.role='po') AND NOT EXISTS(SELECT 1 FROM approval_deliveries d WHERE d.approval_id=a.id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='approval' AND x.id=a.id)`, func(r *sql.Rows) ([]string, error) {
		var id, project, task, title, body, requester string
		err := r.Scan(&id, &project, &task, &title, &body, &requester)
		return []string{id, project, task, title, body, requester}, err
	})
	if err != nil {
		return err
	}
	for _, a := range rows {
		author := "The project owner requests your decision"
		if a[5] == root {
			author = "Root requests your decision"
		}
		if err := deliverApprovalMessage(tx, a[0], a[1], a[2], author, a[3], a[4], nil); err != nil {
			return err
		}
	}
	return nil
}

// A canonical private question can survive one stray project field. Erase the
// untrusted field instead of promoting it to context or project authority.
func normalizeDetachedRootApproval(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) (runtimeapi.Result, error) {
	if j.Project != "" || j.Task != "" || len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 {
		return result, nil
	}
	action := result.Actions[0]
	if action.Type != "request_approval" || action.Project == "" {
		return result, nil
	}
	action.Project = ""
	want := runtimeapi.Action{Type: "request_approval", Title: action.Title, Body: action.Body, Recipient: action.Recipient}
	if !reflect.DeepEqual(action, want) || (action.Recipient != "" && action.Recipient != operator) ||
		strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" {
		return result, nil
	}
	var privateInput bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages
		WHERE id=? AND sender='operator' AND recipient='root' AND role='operator'
		AND room_id=? AND project_id IS NULL AND task_id IS NULL)`, j.Source, directRoom(operator, root)).Scan(&privateInput)
	if err != nil || !privateInput {
		return result, err
	}
	result.Actions = []runtimeapi.Action{action}
	return result, nil
}

func rootApprovalAnswerText(decision, title, body, note string) string {
	text := "Operator " + decision + " “" + title + "”.\n" + body
	if note != "" {
		text += "\n\nOperator decision note: " + note
	}
	return text
}
