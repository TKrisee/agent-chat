package service

import (
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"agentchat/src/internal/runtimeapi"
)

var errStalledReceiptCorrectionRepeated = workItemPlanning("the same correction was already assigned on unchanged receipt evidence")

var errStalledReceiptCorrectionMissing = workItemPlanning("the receipt review did not specify an actionable correction")

// Reject malformed or placeholder text at the authority boundary. A syntactically
// plausible correction is still a PO decision, never a service inference.
func stalledReceiptCorrectionSpecified(value, issue, receipt string, state bool) bool {
	text := strings.TrimSpace(value)
	if text == "" || len(text) > 4096 {
		return false
	}
	lower := strings.ToLower(text)
	for _, id := range []string{issue, receipt} {
		lower = strings.ReplaceAll(lower, strings.ToLower(id), "")
	}
	lower = strings.TrimFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	switch lower {
	case "", "for", "on", "issue", "task", "receipt", "todo", "tbd", "fix", "revise", "correct", "none", "n/a", "na", "as requested":
		return false
	}
	if state {
		return strings.ContainsFunc(lower, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) })
	}
	return strings.ContainsFunc(lower, unicode.IsLetter) && len(strings.Fields(lower)) >= 2
}

func (s *Service) settleMissingStalledReceiptCorrection(tx *sql.Tx, j job, payload []byte, diagnostic string, retry bool) error {
	offer := j.Request.ReceiptRevision
	if offer == nil {
		return errStalledReceiptScopeChanged
	}
	if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, diagnostic, j.ID); err != nil {
		return err
	}
	var already bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM stalled_receipt_disposition_retries WHERE receipt_id=?)`, offer.ReceiptID).Scan(&already); err != nil {
		return err
	}
	if retry && !already {
		po, err := getAgent(tx, j.Agent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err = s.enqueueStalledSliceReviewRecovery(tx, j, po, nil, false, "", offer.ReceiptID); err != nil {
				return err
			}
			if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM stalled_receipt_disposition_retries WHERE rejected_review_id=?)`, j.ID).Scan(&already); err != nil {
				return err
			}
			if already {
				return s.reconcileAfterCompletion(tx, j.Project)
			}
		}
	}
	_, current, err := s.stalledRevisionAuthority(tx, j)
	if err != nil {
		return err
	}
	if !current {
		return s.reconcileAfterCompletion(tx, j.Project)
	}
	note := "The receipt remains unaccepted. The review did not state a concrete correction and no revision was assigned."
	if !retry {
		note = "The receipt remains unaccepted. The same correction was already assigned on unchanged evidence; no revision was assigned."
	}
	if err = addMessage(tx, newID(), "service", j.Agent, "system", note, j.Project, j.Task); err != nil {
		return err
	}
	return s.parkRecoveredSliceReview(tx, j, payload, diagnostic)
}

func malformedStalledReceiptSource(tx *sql.Tx, j job) *sql.Row {
	return tx.QueryRow(`SELECT retry.receipt_id FROM stalled_receipt_disposition_retries retry
	 JOIN jobs previous ON previous.id=retry.rejected_review_id AND previous.task_id=? AND previous.agent_id=? AND previous.project_id=?
	   AND previous.kind='review' AND previous.status='completed' AND previous.diagnostic=? AND previous.result IS NOT NULL
	 JOIN jobs fresh ON fresh.id=retry.review_job_id AND fresh.source_id=?
	 JOIN independent_review_workspaces custody ON custody.job_id=previous.id AND custody.receipt_id=retry.receipt_id
	 WHERE retry.review_job_id=?`, j.Task, j.Agent, j.Project, errStalledReceiptCorrectionMissing.Error(), j.Source, j.ID)
}

func stalledRevisionContentPresent(action runtimeapi.Action, req runtimeapi.Request, scope stalledRevisionScope) bool {
	if !stalledReceiptCorrectionSpecified(action.Body, scope.issue, scope.receipt, false) {
		return false
	}
	if !req.StalledReceiptDecision {
		return action.ReceiptRevisionExpectedResult == "" && action.ReceiptRevisionObserved == "" && action.ReceiptRevisionRequired == ""
	}
	norm := func(value string) string {
		return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
				return ' '
			}
			return unicode.ToLower(r)
		}, value)), " ")
	}
	return stalledReceiptCorrectionSpecified(action.ReceiptRevisionExpectedResult, scope.issue, scope.receipt, false) &&
		stalledReceiptCorrectionSpecified(action.ReceiptRevisionObserved, scope.issue, scope.receipt, true) &&
		stalledReceiptCorrectionSpecified(action.ReceiptRevisionRequired, scope.issue, scope.receipt, true) &&
		norm(action.ReceiptRevisionObserved) != norm(action.ReceiptRevisionRequired)

}
