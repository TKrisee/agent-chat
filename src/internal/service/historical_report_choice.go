package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type HistoricalReportChoice struct {
	OptionA string    `json:"option_a"`
	OptionB string    `json:"option_b"`
	Status  string    `json:"status"`
	At      time.Time `json:"at"`
	Note    string    `json:"note,omitempty"`
}

// labelHistoricalReportChoice adds a display annotation to an explicitly named,
// already answered Root report card. It never writes a choice or decision.
func (s *Service) labelHistoricalReportChoice(w http.ResponseWriter, r *http.Request) {
	approval := r.PathValue("id")
	var input struct {
		Card     string `json:"card_message_id"`
		Decision string `json:"decision_message_id"`
		OptionA  string `json:"option_a"`
		OptionB  string `json:"option_b"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	validLabel := func(label string) bool {
		return len(label) > 0 && len(label) <= 240 && utf8.ValidString(label) &&
			strings.TrimSpace(label) == label && !strings.ContainsAny(label, "\r\n\x00")
	}
	if !clientID.MatchString(approval) || !clientID.MatchString(input.Card) || !clientID.MatchString(input.Decision) ||
		!validLabel(input.OptionA) || !validLabel(input.OptionB) || strings.EqualFold(input.OptionA, input.OptionB) {
		httpFailure(w, fmt.Errorf("%w: provide the exact original card and decision receipts and two distinct option labels", errInvalid))
		return
	}
	err := s.writeCurrentRow("approval", approval, func(tx *sql.Tx) error {
		var exact string
		err := tx.QueryRow(`SELECT response.id
			FROM approvals a JOIN project_report_decisions binding ON binding.approval_id=a.id
			JOIN approval_deliveries d ON d.approval_id=a.id
			JOIN messages shown ON shown.id=d.message_id AND shown.sender='root' AND shown.recipient='operator'
			  AND shown.role='root' AND shown.room_id='dm:operator:root'
			  AND shown.project_id=a.project_id AND shown.task_id=a.task_id
			JOIN messages response ON response.id=binding.decision_message_id AND response.sender='operator' AND response.recipient='root'
			  AND response.role='operator' AND response.room_id=shown.room_id
			  AND response.project_id=a.project_id AND response.task_id=a.task_id
			WHERE a.id=? AND shown.id=? AND response.id=? AND a.requested_by='root' AND a.status IN ('approved','denied')`,
			approval, input.Card, input.Decision).Scan(&exact)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: the exact answered Root report card and its authenticated response are required", errConflict)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO historical_report_choice_labels
			(card_message_id,approval_id,decision_message_id,option_a,option_b)
			VALUES(?,?,?,?,?) ON CONFLICT(approval_id) DO NOTHING`, input.Card, approval, input.Decision, input.OptionA, input.OptionB); err != nil {
			return err
		}
		var unchanged bool
		if err := tx.QueryRow(`SELECT option_a=? AND option_b=? FROM historical_report_choice_labels WHERE approval_id=?`,
			input.OptionA, input.OptionB, approval).Scan(&unchanged); err != nil {
			return err
		}
		if !unchanged {
			return fmt.Errorf("%w: this historical choice already has different labels", errConflict)
		}
		return nil
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
