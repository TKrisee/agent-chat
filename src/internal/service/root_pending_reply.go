package service

import (
	"database/sql"
	"errors"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func ordinaryRootContextRefresh(req runtimeapi.Request) bool {
	return req.Role == "root" && req.RootFileHandoffProject == "" && !strings.HasPrefix(req.Instructions, "App-owned status snapshot v1 at ")
}

func ordinaryRootReplyText(text string) bool {
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		return false
	}
	_, continuation := continuationReference(text)
	return !continuation
}

// The message and its quote are already authenticated and stored in this
// transaction. Claims use the same write transaction boundary as this insert.
func recordPendingRootReply(tx *sql.Tx, id, quoted, text string) (bool, error) {
	if quoted == "" || !ordinaryRootReplyText(text) {
		return false, nil
	}
	var originalText string
	var anchor rawJob
	err := tx.QueryRow(`SELECT j.id,original.text,j.request
		FROM messages parent
		JOIN jobs j ON j.source_id=parent.id OR j.id=(SELECT r.job_id FROM root_pending_reply_inputs r WHERE r.message_id=parent.id)
		JOIN messages original ON original.id=j.source_id
		WHERE parent.id=? AND parent.sender='operator' AND parent.recipient='root' AND parent.role='operator'
		AND parent.room_id='dm:operator:root' AND parent.project_id IS NULL AND parent.task_id IS NULL
		AND original.sender=parent.sender AND original.recipient=parent.recipient AND original.room_id=parent.room_id
		AND original.role='operator' AND original.project_id IS NULL AND original.task_id IS NULL
		AND j.agent_id='root' AND j.kind='operator_message' AND j.status='pending'
		AND j.project_id IS NULL AND j.task_id IS NULL AND j.result IS NULL AND j.diagnostic IS NULL
		AND NOT EXISTS(SELECT 1 FROM message_replies q JOIN messages prior ON prior.id=q.parent_id
			WHERE q.message_id=original.id AND (prior.sender<>'operator' OR prior.recipient<>'root' OR prior.role<>'operator' OR prior.room_id<>original.room_id))
		AND NOT EXISTS(SELECT 1 FROM root_clean_handoffs h WHERE h.origin_id=original.id)
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing t WHERE t.job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)
		AND NOT EXISTS(SELECT 1 FROM task_origins o WHERE o.message_id=original.id)
		AND NOT EXISTS(SELECT 1 FROM project_workspace_jobs w WHERE w.job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM persistent_workspace_jobs w WHERE w.job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM clean_workspace_jobs w WHERE w.job_id=j.id)`, quoted).Scan(&anchor.ID, &originalText, &anchor.request)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !ordinaryRootReplyText(originalText) {
		return false, nil
	}
	if err = anchor.decodeRequest(); err != nil {
		return false, err
	}
	if !ordinaryRootContextRefresh(anchor.Request) {
		return false, nil
	}
	_, err = tx.Exec(`INSERT INTO root_pending_reply_inputs(message_id,job_id) VALUES(?,?)`, id, anchor.ID)
	return err == nil, err
}

func pendingRootReplyGuidance(tx *sql.Tx, jobID, original string) (string, error) {
	ids, err := querySlice(tx, `SELECT m.id FROM root_pending_reply_inputs r JOIN messages m ON m.id=r.message_id
		WHERE r.job_id=? ORDER BY m.seq`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, jobID)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	return "\nCurrent operator inputs for this turn: original message " + original +
		" and its linked replies, in order: " + strings.Join(ids, ", ") +
		". Read their exact text and attachments in context. Address all requested work in one turn. Use separate assignments for distinct scopes when needed.\n", nil
}
