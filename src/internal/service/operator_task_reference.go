package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

// shareOperatorTaskReference grants one operator-owned attachment to the
// appointed PO on a specific active parent. It does not enqueue a turn.
func (s *Service) shareOperatorTaskReference(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 2 || len(r.PostForm["id"]) != 1 || len(r.PostForm["attachment"]) != 1 {
		httpFailure(w, fmt.Errorf("%w: expected id and attachment", errInvalid))
		return
	}
	id, attachment, task := r.PostForm.Get("id"), r.PostForm.Get("attachment"), r.PathValue("id")
	if !continuationID.MatchString(id) || !continuationID.MatchString(attachment) || !continuationID.MatchString(task) {
		httpFailure(w, fmt.Errorf("%w: invalid reference identity", errInvalid))
		return
	}
	err := s.write(func(tx *sql.Tx) error {
		var project, po string
		e := tx.QueryRow(`SELECT t.project_id,p.po_id FROM tasks t JOIN projects p ON p.id=t.project_id AND p.stopped=0 JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id WHERE t.id=? AND t.status='assigned' AND t.owner_id=p.po_id AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=p.po_id))`, task).Scan(&project, &po)
		if errors.Is(e, sql.ErrNoRows) {
			return fmt.Errorf("%w: task or PO unavailable", errWorkflow)
		}
		if e != nil {
			return e
		}
		var allowed int
		if e = tx.QueryRow(`SELECT count(*) FROM attachments a JOIN messages m ON m.id=a.message_id WHERE a.id=? AND m.sender='operator' AND m.role='operator'`, attachment).Scan(&allowed); e != nil {
			return e
		}
		if allowed != 1 {
			return fmt.Errorf("%w: operator attachment unavailable", errWorkflow)
		}
		var existing int
		if e = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=?`, id).Scan(&existing); e != nil {
			return e
		}
		if existing != 0 {
			var matches int
			if e = tx.QueryRow(`SELECT count(*) FROM messages m JOIN attachment_shares x ON x.message_id=m.id WHERE m.id=? AND m.sender='operator' AND m.recipient=? AND m.role='operator' AND m.project_id=? AND m.task_id=? AND x.attachment_id=?`, id, po, project, task, attachment).Scan(&matches); e != nil {
				return e
			}
			if matches == 1 {
				return nil
			}
			return fmt.Errorf("%w: reference id already used", errWorkflow)
		}
		if e = addMessage(tx, id, operator, po, "operator", "The operator shared one selected reference for this task.", project, task); e != nil {
			return e
		}
		_, e = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, id, attachment)
		return e
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
