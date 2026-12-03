package service

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"
)

type productQuestionResolution struct {
	Status     string `json:"status"`
	QuestionID string `json:"message_id"`
	ReportID   string `json:"report_id"`
	EvidenceID string `json:"evidence_message_id"`
	Reason     string `json:"reason"`
	Actor      string `json:"actor"`
	NoticeID   string `json:"notice_id"`
}

// resolveProductQuestionElsewhere records the operator's maintenance
// attestation. The existing choice remains on its original transport.
func (s *Service) resolveProductQuestionElsewhere(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ReportID   string `json:"report_id"`
		EvidenceID string `json:"evidence_message_id"`
		Reason     string `json:"reason"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	id := r.PathValue("id")
	input.Reason = strings.TrimSpace(input.Reason)
	if !clientID.MatchString(id) || !clientID.MatchString(input.ReportID) || !clientID.MatchString(input.EvidenceID) ||
		input.Reason == "" || len(input.Reason) > 512 || !utf8.ValidString(input.Reason) || strings.ContainsRune(input.Reason, 0) {
		httpFailure(w, errInvalid)
		return
	}
	out := productQuestionResolution{Status: "resolved_elsewhere", QuestionID: id, ReportID: input.ReportID, EvidenceID: input.EvidenceID, Reason: input.Reason, Actor: operator}
	err := s.write(func(tx *sql.Tx) error {
		var source, parent, project, po, report string
		var answered bool
		err := tx.QueryRow(`SELECT q.po_message_id,q.parent_id,shown.project_id,original.sender,q.report_id,
   q.answer_id IS NOT NULL OR q.assessment_job_id IS NOT NULL OR q.assessment_id IS NOT NULL
       OR EXISTS(SELECT 1 FROM product_choice_cards c WHERE c.message_id=shown.id AND c.answer_id IS NOT NULL)
   FROM po_product_questions q
   JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator'
     AND shown.role='root' AND shown.room_id='dm:operator:root' AND shown.task_id=q.parent_id
   JOIN messages original ON original.id=q.po_message_id AND original.role='po' AND original.recipient='root'
     AND original.task_id=q.parent_id AND original.project_id=shown.project_id
   WHERE shown.id=?`, id).Scan(&source, &parent, &project, &po, &report, &answered)
		if errors.Is(err, sql.ErrNoRows) {
			return errAbsent
		}
		if err != nil {
			return err
		}
		if report != input.ReportID || answered {
			return errConflict
		}

		var previousEvidence, previousReason string
		err = tx.QueryRow("SELECT evidence_message_id,reason,notice_id FROM product_question_external_resolutions WHERE question_id=? AND actor='operator'", source).
			Scan(&previousEvidence, &previousReason, &out.NoticeID)
		if err == nil {
			if previousEvidence != input.EvidenceID || previousReason != input.Reason {
				return errConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, current, err := productReceiptFor(tx, parent, project, po, report)
		if err != nil {
			return err
		}
		if !current {
			return errConflict
		}

		// The legacy callback's exact source is authenticated by the application.
		// Similar text or a matching tracker issue cannot substitute for this edge.
		var proof bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages decision
      JOIN messages shown ON shown.id=? AND decision.seq>shown.seq
      JOIN jobs callback ON callback.source_id=decision.id AND callback.task_id=decision.task_id AND callback.project_id=decision.project_id
       AND callback.agent_id=decision.recipient AND callback.kind IN ('approval_approved','approval_denied')
       AND callback.status='completed' AND COALESCE(callback.diagnostic,'')=''
      WHERE decision.id=? AND decision.sender='operator' AND decision.recipient=? AND decision.role='operator'
        AND decision.room_id=? AND decision.task_id=? AND decision.project_id=?
        AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=callback.id)
        AND NOT EXISTS(SELECT 1 FROM product_question_external_resolutions used WHERE used.evidence_message_id=decision.id))`,
			id, input.EvidenceID, po, directRoom(operator, po), parent, project).Scan(&proof)
		if err != nil {
			return err
		}
		if !proof {
			return errConflict
		}

		out.NoticeID = newID()
		if err := operatorRootNoticeWithID(tx, out.NoticeID, project, parent,
			"You marked this question resolved elsewhere and linked an existing operator decision. No new choice or work was recorded."); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", out.NoticeID, id); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO product_question_external_resolutions(question_id,evidence_message_id,actor,reason,notice_id) VALUES(?,?,?,?,?)",
			source, input.EvidenceID, operator, input.Reason, out.NoticeID)
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, out)
}
