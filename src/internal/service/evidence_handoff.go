package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var errRootFileProjectUnavailable = errors.New("active project owner unavailable")

func rootFileHandoffProject(tx *sql.Tx, source string) (string, error) {
	var project string
	err := tx.QueryRow(`SELECT project_id FROM root_file_handoff_sources WHERE source_id=?`, source).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return project, err
}

func pinRootFileHandoff(tx *sql.Tx, source, project string) error {
	rows, err := tx.Exec(`INSERT INTO root_file_handoff_sources(source_id,project_id,po_id)
		SELECT ?,p.id,a.id FROM projects p JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
		WHERE p.id=? AND p.stopped=0 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)`, source, project)
	if err != nil {
		return err
	}
	n, err := rows.RowsAffected()
	if err == nil && n != 1 {
		return errRootFileProjectUnavailable
	}
	return err
}

// handoffEvidence shares a Root summary and only explicitly selected, operator-pinned files.
func (s *Service) handoffEvidence(tx *sql.Tx, j job, action runtimeapi.Action) error {
	if j.Agent != root || j.Kind != "operator_message" || !projectID.MatchString(action.Project) || strings.TrimSpace(action.Body) == "" || action.Title != "" || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" {
		return fmt.Errorf("%w: evidence handoff requires an exact project and summary", errWorkflow)
	}
	var po string
	err := tx.QueryRow(`SELECT p.po_id FROM projects p JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id JOIN messages m ON m.id=? AND m.sender=? AND m.recipient=? AND m.role='operator' AND m.room_id=? WHERE p.id=?`, j.Source, operator, root, directRoom(operator, root), action.Project).Scan(&po)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: evidence handoff source or project unavailable", errWorkflow)
	}
	if err != nil {
		return err
	}
	target, err := rootFileHandoffProject(tx, j.Source)
	if err != nil {
		return err
	}
	if target != "" || len(action.ReferenceIDs) > 0 {
		if target != action.Project || len(action.ReferenceIDs) == 0 || len(action.ReferenceIDs) > 32 {
			return fmt.Errorf("%w: selected files require the exact operator-pinned project", errWorkflow)
		}
		var current int
		if err := tx.QueryRow(`SELECT count(*) FROM root_file_handoff_sources pin
			JOIN projects p ON p.id=pin.project_id AND p.po_id=pin.po_id AND p.stopped=0
			WHERE pin.source_id=? AND pin.po_id=?
			AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=pin.po_id)`, j.Source, po).Scan(&current); err != nil {
			return err
		}
		if current != 1 {
			return fmt.Errorf("%w: pinned project owner is no longer available", errWorkflow)
		}
	}
	var existing string
	err = tx.QueryRow(`SELECT h.message_id FROM root_evidence_handoffs h JOIN messages m ON m.id=h.message_id
		WHERE h.source_id=? AND h.project_id=? AND m.sender='root' AND m.recipient=? AND m.text=?`,
		j.Source, action.Project, po, action.Body).Scan(&existing)
	if err == nil {
		ids, err := querySlice(tx, `SELECT attachment_id FROM attachment_shares WHERE message_id=? ORDER BY attachment_id`,
			func(r *sql.Rows) (string, error) { var id string; err := r.Scan(&id); return id, err }, existing)
		if err != nil {
			return err
		}
		requested := slices.Clone(action.ReferenceIDs)
		slices.Sort(requested)
		if slices.Equal(ids, requested) {
			return nil
		}
		return fmt.Errorf("%w: evidence handoff already recorded with different files", errConflict)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	id := newID()
	if err := addMessage(tx, id, root, po, "root", action.Body, action.Project, ""); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO root_evidence_handoffs(message_id,source_id,project_id) VALUES(?,?,?)`, id, j.Source, action.Project); err != nil {
		return err
	}
	for _, attachment := range action.ReferenceIDs {
		rows, err := tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
			SELECT ?,id FROM attachments WHERE id=? AND message_id=? ON CONFLICT DO NOTHING`, id, attachment, j.Source)
		if err != nil {
			return err
		}
		n, err := rows.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%w: selected attachment is foreign or repeated", errWorkflow)
		}
	}
	if target != "" {
		if err := operatorRootNotice(tx, action.Project, "", fmt.Sprintf("Root forwarded %d selected file(s) from your upload %s to the project owner. Delivery receipt: %s.", len(action.ReferenceIDs), j.Source, id)); err != nil {
			return err
		}
	}
	return s.queuePOEvidence(tx, action.Project)
}

// offerOperatorHoldResolution mirrors the existing narrow hold authorization
// for newly created Root turns; the authoritative action check still reruns it.
func (s *Service) offerOperatorHoldResolution(tx *sql.Tx, source string) (bool, error) {
	var text, reply string
	var seq int64
	err := tx.QueryRow(`SELECT m.text,m.seq,COALESCE(r.parent_id,'') FROM messages m LEFT JOIN message_replies r ON r.message_id=m.id WHERE m.id=? AND m.sender=? AND m.recipient=? AND m.role='operator' AND m.room_id=?`, source, operator, root, directRoom(operator, root)).Scan(&text, &seq, &reply)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	holds, truncated, err := s.activeHolds(tx)
	if err != nil {
		return false, err
	}
	for _, h := range holds {
		if !clearHoldAuthorization(text, h.task) {
			continue
		}
		allowed, err := s.holdCanResolve(tx, h)
		if err != nil {
			return false, err
		}
		if !allowed {
			continue
		}
		var rootSeq int64
		if err := tx.QueryRow(`SELECT seq FROM messages WHERE id=? AND sender=? AND recipient=? AND task_id=?`, h.rootMessage, root, operator, h.task).Scan(&rootSeq); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return false, err
		}
		if seq <= rootSeq {
			continue
		}
		if strings.Contains(text, h.task) || reply == h.rootMessage {
			return true, nil
		}
		var latest string
		err = tx.QueryRow(`SELECT id FROM messages WHERE sender=? AND recipient=? AND room_id=? AND seq<? ORDER BY seq DESC LIMIT 1`, root, operator, directRoom(root, operator), seq).Scan(&latest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil && latest == h.rootMessage && !truncated && len(holds) == 1 {
			return true, nil
		}
	}
	return false, nil
}
