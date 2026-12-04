package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"agentchat/src/internal/runtimeapi"
)

type legacyReportDecisionInput struct {
	RootJob        string `json:"root_job_id"`
	ReportDelivery string `json:"report_delivery_id"`
	ShareAnswer    bool   `json:"share_answer_with_report_owner"`
}

// An explicit operator association lets an older private card deliver the
// existing answer to its verified report owner without making a second card.
func (s *Service) associateLegacyReportDecision(w http.ResponseWriter, r *http.Request) {
	approval := r.PathValue("id")
	var input legacyReportDecisionInput
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	if !clientID.MatchString(approval) || !clientID.MatchString(input.RootJob) || !clientID.MatchString(input.ReportDelivery) || !input.ShareAnswer {
		httpFailure(w, fmt.Errorf("%w: provide the exact approval, original Root job and accepted report delivery IDs, and authorize sharing the exact decision and note with that report owner", errInvalid))
		return
	}
	var queued bool
	created := false
	err := s.writeCurrentRow("approval", approval, func(tx *sql.Tx) error {
		var prior legacyReportDecisionInput
		err := tx.QueryRow("SELECT root_job_id,report_delivery_id FROM legacy_report_decision_links WHERE approval_id=?", approval).
			Scan(&prior.RootJob, &prior.ReportDelivery)
		if err == nil {
			prior.ShareAnswer = true
			if prior != input {
				return fmt.Errorf("%w: the approval already has a different accepted report association", errConflict)
			}
			return tx.QueryRow("SELECT owner_message_id IS NOT NULL FROM project_report_decisions WHERE approval_id=?", approval).Scan(&queued)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		queued, err = s.bindLegacyReportDecision(tx, approval, input)
		created = err == nil
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	status := http.StatusOK
	if created {
		s.signal()
		status = http.StatusAccepted
	}
	respond(w, status, map[string]any{"approval_id": approval, "report_delivery_id": input.ReportDelivery, "owner_assessment_queued": queued})
}

func (s *Service) bindLegacyReportDecision(tx *sql.Tx, approval string, input legacyReportDecisionInput) (bool, error) {
	var title, body, status, note, operatorSource, operatorText string
	var result []byte
	err := tx.QueryRow(`SELECT a.title,a.body,a.status,COALESCE(n.note,''),origin.id,origin.text,j.result
		FROM approvals a JOIN approval_deliveries ad ON ad.approval_id=a.id
		JOIN messages card ON card.id=ad.message_id AND card.sender='root' AND card.recipient='operator'
		 AND card.role='root' AND card.room_id='dm:operator:root' AND card.project_id IS NULL AND card.task_id IS NULL
		JOIN jobs j ON j.id=? AND j.agent_id='root' AND j.kind='operator_message' AND j.status='completed'
		 AND j.project_id IS NULL AND j.task_id IS NULL AND j.result IS NOT NULL AND COALESCE(j.diagnostic,'')=''
		JOIN job_attempt_timing attempt ON attempt.job_id=j.id AND attempt.outcome='completed'
		 AND attempt.invoked_at IS NOT NULL AND attempt.returned_at>=attempt.invoked_at
		 AND card.at BETWEEN attempt.returned_at-1 AND attempt.settled_at+1
		JOIN messages origin ON origin.id=j.source_id AND origin.sender='operator' AND origin.recipient='root'
		 AND origin.role='operator' AND origin.room_id=card.room_id AND origin.project_id IS NULL AND origin.task_id IS NULL
		 AND origin.seq<card.seq
		LEFT JOIN approval_decision_notes n ON n.approval_id=a.id
		WHERE a.id=? AND a.requested_by='root' AND a.project_id IS NULL AND a.task_id IS NULL
		 AND NOT EXISTS(SELECT 1 FROM project_report_decisions d WHERE d.approval_id=a.id)
		 AND NOT EXISTS(SELECT 1 FROM approvals other WHERE other.id<>a.id AND other.requested_by='root'
		  AND other.project_id IS NULL AND other.task_id IS NULL AND other.title=a.title AND other.body=a.body)
		 AND NOT EXISTS(SELECT 1 FROM legacy_report_decision_links link WHERE link.root_job_id=j.id)`,
		input.RootJob, approval).Scan(&title, &body, &status, &note, &operatorSource, &operatorText, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: the exact original private approval and authenticated completed Root job could not be verified", errConflict)
	}
	if err != nil {
		return false, err
	}
	recorded, err := decodePersistedResult(result)
	if err != nil {
		return false, err
	}
	if !legacyReportDecisionMatches(recorded, title, body) ||
		!namesReportDelivery(operatorText, input.ReportDelivery) || !namesReportDelivery(body, input.ReportDelivery) {
		return false, fmt.Errorf("%w: the original Root result or authenticated request did not identify this exact decision and report receipt", errConflict)
	}
	var report, project, task string
	err = tx.QueryRow(`SELECT j.source_id,j.project_id,j.task_id FROM project_report_deliveries d
		JOIN jobs j ON j.id=d.relay_job_id AND j.agent_id='root' AND j.kind='project_report'
		 AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
		JOIN messages m ON m.id=d.message_id AND m.sender='root' AND m.recipient='operator' AND m.role='root'
		 AND m.room_id='dm:operator:root' AND m.project_id=j.project_id AND m.task_id=j.task_id
		JOIN messages source ON source.id=? AND m.seq<source.seq
		JOIN accepted_task_reports accepted ON accepted.message_id=j.source_id AND accepted.task_id=j.task_id
		JOIN projects current ON current.id=j.project_id AND current.stopped=0
		WHERE d.message_id=? AND NOT EXISTS(SELECT 1 FROM project_report_decisions used WHERE used.report_message_id=j.source_id)`,
		operatorSource, input.ReportDelivery).Scan(&report, &project, &task)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: the exact accepted report receipt is unavailable or already associated", errConflict)
	}
	if err != nil {
		return false, err
	}
	if err := verifyProjectReportSource(tx, job{Source: report, Project: project, Task: task}); err != nil {
		if errors.Is(err, errWorkflow) {
			return false, fmt.Errorf("%w: the original report owner is no longer current", errConflict)
		}
		return false, err
	}
	if _, err := tx.Exec("INSERT INTO project_report_decisions(approval_id,report_message_id) VALUES(?,?)", approval, report); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO legacy_report_decision_links(approval_id,root_job_id,operator_source_id,report_delivery_id)
		VALUES(?,?,?,?)`, approval, input.RootJob, operatorSource, input.ReportDelivery); err != nil {
		return false, err
	}
	if status == "pending" {
		return false, nil
	}
	answer := rootApprovalAnswerText(status, title, body, note)
	var decision string
	err = tx.QueryRow(`SELECT m.id FROM detached_root_decision_receipts receipt
		JOIN messages m ON m.id=receipt.decision_message_id AND m.sender='operator' AND m.recipient='root'
		 AND m.role='operator' AND m.room_id='dm:operator:root' AND m.project_id IS NULL AND m.task_id IS NULL
		WHERE receipt.approval_id=? AND m.text=?`, approval, answer).Scan(&decision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: the existing answer has no authenticated application receipt for this approval", errConflict)
	}
	if err != nil {
		return false, err
	}
	if _, err := s.relayReportDecisionAnswer(tx, approval, decision, "", "", answer); err != nil {
		return false, err
	}

	var queued bool
	err = tx.QueryRow("SELECT owner_message_id IS NOT NULL FROM project_report_decisions WHERE approval_id=?", approval).Scan(&queued)
	return queued, err
}

func namesReportDelivery(text, receipt string) bool {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
	})
	return slices.Contains(words, receipt)
}

func legacyReportDecisionMatches(recorded runtimeapi.Result, title, body string) bool {
	if len(recorded.Actions) != 1 || len(recorded.Attachments) != 0 {
		return false
	}
	a := recorded.Actions[0]
	if a.Recipient != "" && a.Recipient != operator {
		return false
	}
	return reflect.DeepEqual(a, runtimeapi.Action{Type: "request_approval", Title: title, Body: body, Recipient: a.Recipient})
}
