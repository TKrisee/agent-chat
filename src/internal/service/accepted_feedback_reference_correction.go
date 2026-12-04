package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// The legacy service diagnostic is emitted specifically from choice publication
// inside apply_result. complete rolls back that savepoint before recording it.
func (s *Service) correctRejectedFeedbackReferences(tx *sql.Tx, id string) (bool, error) {
	var report string
	var payload []byte
	err := tx.QueryRow(`SELECT f.report_id,j.result
		FROM accepted_report_feedback f JOIN jobs j ON j.id=f.review_job_id
		JOIN job_attempt_timing a ON a.job_id=j.id AND a.ordinal=1 AND a.outcome='completed'
		 AND a.invoked_at>=a.claimed_at AND a.returned_at>=a.invoked_at AND a.settled_at>=a.returned_at
		WHERE j.id=? AND j.kind=? AND j.status='completed' AND j.task_id IS NULL AND j.diagnostic=? AND j.result IS NOT NULL
		 AND f.assessment_id IS NULL AND f.question_id IS NULL AND f.answer_job_id IS NULL AND f.acknowledgment_id IS NULL
		 AND NOT EXISTS(SELECT 1 FROM job_attempt_timing extra WHERE extra.job_id=j.id AND extra.ordinal<>1)
		 AND NOT EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=j.id)
		 AND NOT EXISTS(SELECT 1 FROM po_product_questions q WHERE q.report_id=f.report_id)
		 AND NOT EXISTS(SELECT 1 FROM accepted_report_feedback_reference_corrections r WHERE r.report_id=f.report_id)
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)`,
		id, runtimeapi.AcceptedReportFeedbackKind, acceptedFeedbackReferenceDiagnostic).Scan(&report, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", id))
	if err != nil {
		return false, err
	}
	if err := raw.decodeRequest(); err != nil {
		return false, err
	}
	old := raw.job
	current, err := s.acceptedFeedbackCurrent(tx, old)
	if err != nil || !current {
		return false, err
	}
	owner, err := acceptedFeedbackProvider(tx, old.Agent)
	if err != nil || old.Request.Effort != owner.Effort {
		return false, err
	}
	// Reconstruct only whether the recorded rejected output contained a bad
	// reference. Never interpret, substitute, or forward its proposed choice.
	var result runtimeapi.Result
	if json.Unmarshal(payload, &result) != nil || strings.TrimSpace(result.Text) == "" ||
		len(result.Actions) != 1 || len(result.Attachments) != 0 {
		return false, nil
	}
	action := result.Actions[0]
	if !runtimeapi.AcceptedReportFeedbackChoiceShape(action) || action.Project != old.Project ||
		validateProductChoice(action.ProductChoice) != nil {
		return false, nil
	}
	refs := old.Request.Context[0].Attachments
	evidence, err := readAcceptedFeedbackReport(tx, old.Project, old.Agent, report)
	if errors.Is(err, errWorkflow) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(refs) == 0 || !slices.ContainsFunc(action.ReferenceIDs, func(id string) bool {
		return !slices.ContainsFunc(refs, func(a runtimeapi.AttachmentRef) bool { return a.ID == id })
	}) {
		return false, nil
	}
	// Pin the previously offered inputs again. Changing routes, current
	// evidence or the goal must use the existing explicit review path.
	for _, ref := range refs {
		if !slices.Contains(evidence.ids, ref.ID) {
			return false, nil
		}
	}
	notice := newID()
	if err := operatorRootNoticeWithID(tx, notice, old.Project, "", "The accepted report question cited an unoffered file. No question was published. The project owner will assess the same reviewed evidence once more."); err != nil {
		return false, err
	}
	next, err := s.insertAcceptedFeedbackJob(tx, old.Project, notice, old.Kind, acceptedFeedbackReferenceCorrection, owner, old.Request.Context)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec("UPDATE accepted_report_feedback SET review_job_id=? WHERE report_id=? AND review_job_id=?", next, report, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO accepted_report_feedback_reference_corrections(report_id,prior_job_id,replacement_job_id)
		VALUES(?,?,?)`, report, id, next); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) reconcileRejectedFeedbackReferences(tx *sql.Tx) error {
	ids, err := querySlice(tx, `SELECT j.id FROM accepted_report_feedback f JOIN jobs j ON j.id=f.review_job_id
		WHERE f.assessment_id IS NULL AND f.question_id IS NULL AND j.kind=? AND j.status='completed' AND j.diagnostic=?
		 AND NOT EXISTS(SELECT 1 FROM accepted_report_feedback_reference_corrections r WHERE r.report_id=f.report_id)
		ORDER BY j.id`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, runtimeapi.AcceptedReportFeedbackKind, acceptedFeedbackReferenceDiagnostic)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.correctRejectedFeedbackReferences(tx, id); err != nil {
			return err
		}
	}
	return nil
}
