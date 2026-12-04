package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// shareOperatorTaskReference grants exact operator-owned attachments to the
// appointed PO on a specific active parent.
func (s *Service) shareOperatorTaskReference(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 2 || len(r.PostForm["id"]) != 1 ||
		len(r.PostForm["attachment"]) == 0 || len(r.PostForm["attachment"]) > 32 {
		httpFailure(w, fmt.Errorf("%w: expected id and attachment", errInvalid))
		return
	}
	id, task := r.PostForm.Get("id"), r.PathValue("id")
	attachments := slices.Clone(r.PostForm["attachment"])
	slices.Sort(attachments)
	if !continuationID.MatchString(id) || !continuationID.MatchString(task) || len(slices.Compact(slices.Clone(attachments))) != len(attachments) ||
		slices.ContainsFunc(attachments, func(attachment string) bool { return !continuationID.MatchString(attachment) }) {
		httpFailure(w, fmt.Errorf("%w: invalid reference identity", errInvalid))
		return
	}
	var queued bool
	err := s.write(func(tx *sql.Tx) error {
		var project, po string
		e := tx.QueryRow(`SELECT t.project_id,p.po_id FROM tasks t JOIN projects p ON p.id=t.project_id AND p.stopped=0 JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id WHERE t.id=? AND t.status='assigned' AND t.owner_id=p.po_id AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=p.po_id))`, task).Scan(&project, &po)
		if errors.Is(e, sql.ErrNoRows) {
			return fmt.Errorf("%w: task or PO unavailable", errWorkflow)
		}
		if e != nil {
			return e
		}
		for _, attachment := range attachments {
			var allowed bool
			if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM attachments a JOIN messages m ON m.id=a.message_id
				WHERE a.id=? AND m.sender='operator' AND m.role='operator')`, attachment).Scan(&allowed); e != nil {
				return e
			}
			if !allowed {
				return fmt.Errorf("%w: operator attachment unavailable", errWorkflow)
			}
		}
		var existing int
		if e = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=?`, id).Scan(&existing); e != nil {
			return e
		}
		if existing != 0 {
			matches, e := querySlice(tx, `SELECT x.attachment_id FROM messages m JOIN attachment_shares x ON x.message_id=m.id
				WHERE m.id=? AND m.sender='operator' AND m.recipient=? AND m.role='operator' AND m.project_id=? AND m.task_id=?
				ORDER BY x.attachment_id`, func(row *sql.Rows) (string, error) {
				var attachment string
				err := row.Scan(&attachment)
				return attachment, err
			}, id, po, project, task)
			if e != nil {
				return e
			}
			if slices.Equal(matches, attachments) {
				return nil
			}
			return fmt.Errorf("%w: reference id already used", errWorkflow)
		}
		text := "The operator shared one selected reference for this task."
		if len(attachments) > 1 {
			text = "The operator shared selected references for this task."
		}
		if e = addMessage(tx, id, operator, po, "operator", text, project, task); e != nil {
			return e
		}
		for _, attachment := range attachments {
			if _, e = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, id, attachment); e != nil {
				return e
			}
		}
		var snapshot string
		e = tx.QueryRow(`SELECT id FROM backlog_snapshots WHERE parent_id=? AND project_id=? AND po_id=? AND status='planning'`, task, project, po).Scan(&snapshot)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		queued, e = s.scheduleStalledBacklogPreparation(tx, snapshot, "", "")
		return e
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	if queued {
		s.signal()
	}
	w.WriteHeader(http.StatusAccepted)
}
