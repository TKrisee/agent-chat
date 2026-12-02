package service

import (
	"database/sql"
	"errors"
	"strings"
)

// canonicalFormalHoldDecision recognizes only stand-alone acts of approval or
// denial. Questions, conditions, notes, and ordinary answers retain normal routing.
func canonicalFormalHoldDecision(text string) string {
	switch strings.ToLower(strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text), ".!"))) {
	case "approve", "i approve", "i approve this request":
		return "approved"
	case "deny", "i deny", "i deny this request":
		return "denied"
	default:
		return ""
	}
}

// persistApprovalDecision is shared by the card and the exact quoted reply.
// Callers resolve the card's consequences in the same transaction.
func persistApprovalDecision(tx *sql.Tx, id, decision, note string) error {
	res, err := tx.Exec(`UPDATE approvals SET status=? WHERE id=? AND status='pending'`, decision, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errConflict
	}
	if note != "" {
		_, err = tx.Exec(`INSERT INTO approval_decision_notes(approval_id,note) VALUES(?,?)`, id, note)
	}
	return err
}

// applyFormalHoldReply returns an empty outcome when the reply is ordinary.
// A decision blocked by current safety checks still belongs in the conversation.
func (s *Service) applyFormalHoldReply(tx *sql.Tx, question, answer, text string) (string, error) {
	decision := canonicalFormalHoldDecision(text)
	if decision == "" {
		return "", nil
	}
	var formalApproval string
	err := tx.QueryRow(`SELECT formal.approval_id FROM approval_deliveries d
		JOIN root_hold_approvals formal ON formal.approval_id=d.approval_id WHERE d.message_id=?`, question).Scan(&formalApproval)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	q, err := quotedHoldAnswerScope(tx, question, answer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if q.approval != formalApproval || q.answer != text {
		return "", nil
	}
	if _, err := tx.Exec("SAVEPOINT formal_hold_reply"); err != nil {
		return "", err
	}
	if err = persistApprovalDecision(tx, q.approval, decision, ""); err == nil {
		var handled bool
		handled, err = s.resolveRootHoldApproval(tx, q.approval, decision, "")
		if err == nil && !handled {
			err = errConflict
		}
	}
	if err != nil {
		if !errors.Is(err, errConflict) && !errors.Is(err, errWorkflow) {
			return "", err
		}
		if _, err = tx.Exec("ROLLBACK TO formal_hold_reply"); err != nil {
			return "", err
		}
		decision = "blocked"
	}
	if _, err := tx.Exec("RELEASE formal_hold_reply"); err != nil {
		return "", err
	}
	if decision == "blocked" {
		return decision, operatorRootNotice(tx, q.project, q.task,
			"Your reply was recorded. The formal decision could not apply under the current hold checks, and the card remains pending.")
	}
	return decision, nil
}
