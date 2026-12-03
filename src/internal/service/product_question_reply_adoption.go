package service

import (
	"database/sql"
	"errors"
	"net/http"
)

// Adopt an exact legacy reply that was stored before answer routing could
// handle its parent. The existing message stays the only operator answer.
func (s *Service) adoptProductQuestionReply(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ReplyID string `json:"reply_message_id"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	id := r.PathValue("id")
	if !clientID.MatchString(id) || !clientID.MatchString(input.ReplyID) {
		httpFailure(w, errInvalid)
		return
	}
	var jobID string
	err := s.write(func(tx *sql.Tx) error {
		var prior string
		err := tx.QueryRow(`SELECT COALESCE(q.answer_id,''),COALESCE(q.assessment_job_id,'')
			FROM po_product_questions q JOIN messages shown ON shown.id=q.root_message_id
			WHERE shown.id=? AND shown.sender='root' AND shown.recipient='operator' AND shown.role='root'
			 AND shown.room_id='dm:operator:root' AND shown.task_id=q.parent_id
			 AND NOT EXISTS(SELECT 1 FROM product_choice_cards c WHERE c.message_id=shown.id)
			 AND NOT EXISTS(SELECT 1 FROM product_question_external_resolutions x WHERE x.question_id=q.po_message_id)`,
			id).Scan(&prior, &jobID)
		if errors.Is(err, sql.ErrNoRows) {
			return errAbsent
		}
		if err != nil {
			return err
		}
		if prior != "" || jobID != "" {
			if prior == input.ReplyID && jobID != "" {
				return nil
			}
			return errConflict
		}
		var eligible bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages reply
			WHERE reply.id=? AND length(trim(reply.text))>0
			 AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=reply.id)
			 AND NOT EXISTS(SELECT 1 FROM root_clean_handoffs h WHERE h.origin_id=reply.id)
			 AND NOT EXISTS(SELECT 1 FROM root_file_handoff_sources h WHERE h.source_id=reply.id)
			 AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.source_id=reply.id))`, input.ReplyID).Scan(&eligible)
		if err != nil {
			return err
		}
		if !eligible {
			return errConflict
		}
		_, queued, err := s.routeProductQuestionAnswer(tx, input.ReplyID, id, false)
		if err != nil {
			return err
		}
		if !queued {
			return errConflict
		}
		return tx.QueryRow("SELECT assessment_job_id FROM po_product_questions WHERE root_message_id=? AND answer_id=?", id, input.ReplyID).Scan(&jobID)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, map[string]string{
		"message_id": id, "answer_id": input.ReplyID, "assessment_job_id": jobID,
	})
}
