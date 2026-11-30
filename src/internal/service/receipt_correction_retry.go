package service

import (
	"database/sql"
	"errors"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const incompleteReceiptDiagnostic = "invalid runtime result: recovery permits only the child receipt review"

type incompleteReceiptCorrection struct{}

func (*incompleteReceiptCorrection) Error() string { return incompleteReceiptDiagnostic }
func (*incompleteReceiptCorrection) Unwrap() error { return errWorkflow }

type staleReceiptCorrection struct{}

func (*staleReceiptCorrection) Error() string {
	return "invalid runtime result: receipt correction authority changed"
}
func (*staleReceiptCorrection) Unwrap() error { return errWorkflow }

func (s *Service) currentReceiptRetry(tx *sql.Tx, j job) (bound, valid bool, err error) {
	if j.Kind != "po_followup" {
		return false, false, nil
	}
	var parent, predecessor, state, diagnostic, source string
	err = tx.QueryRow(`SELECT c.parent_task_id,first.id,first.status,COALESCE(first.diagnostic,''),first.source_id
		FROM po_child_receipt_corrections c JOIN jobs first ON first.id=c.review_job_id AND first.kind='po_followup'
		WHERE c.source_id=?`, j.Source).Scan(&parent, &predecessor, &state, &diagnostic, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil || state != "completed" || diagnostic != incompleteReceiptDiagnostic {
		return true, false, err
	}
	f, err := readPOFollowup(tx, j.Source)
	if err != nil {
		return true, false, err
	}
	prior, err := readPOFollowup(tx, source)
	if err != nil {
		return true, false, err
	}
	if f.ordinal != 2 || f.phase != "review" || f.trigger != prior.trigger || f.assignment != prior.assignment || f.note != prior.note || f.review != prior.review || prior.ordinal != 1 || prior.phase != f.phase {
		return true, false, nil
	}
	var exact bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs job JOIN jobs previous ON previous.id=? AND previous.agent_id=job.agent_id
		AND previous.project_id=job.project_id AND previous.task_id=job.task_id
		JOIN po_child_receipt_corrections c ON c.source_id=job.source_id AND c.task_id=job.task_id
		WHERE job.id=? AND job.source_id=? AND job.agent_id=? AND job.task_id=? AND job.project_id=?
		AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=job.task_id AND later.rowid>job.rowid)
		AND NOT EXISTS(SELECT 1 FROM jobs contested WHERE contested.task_id=job.task_id AND contested.id<>job.id
			AND contested.status IN ('pending','submitted','running','uncertain')))`, predecessor, j.ID, j.Source, j.Agent, j.Task, j.Project).Scan(&exact)
	if err != nil || !exact {
		return true, false, err
	}
	assignment, err := s.poAssignmentSource(tx, j, j.Agent)
	if errors.Is(err, errWorkflow) {
		return true, false, nil
	}
	if err != nil || f.assignment != assignment {
		return true, false, err
	}
	proof, current, err := s.independentReviewReceipt(tx, j)
	return true, current && proof.parent == parent && proof.receipt == f.review, err
}

// retryIncompleteReceipt only schedules a new decision for the original
// worker receipt. It never consumes actions from the incomplete result.
func (s *Service) retryIncompleteReceipt(tx *sql.Tx, j job, result runtimeapi.Result, historical bool) (bool, error) {
	if j.Kind != "po_followup" || j.Task == "" || !j.Request.ChildReceiptOnly || len(result.Attachments) != 0 || len(result.Actions) > 1 {
		return false, nil
	}
	if historical && (len(result.Actions) != 0 || strings.TrimSpace(result.Text) == "" || !j.Request.IndependentReviewIsolation) {
		return false, nil
	}
	f, err := readPOFollowup(tx, j.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || f.phase != "review" || f.ordinal != 1 || f.review == "" {
		return false, err
	}
	var parent string
	err = tx.QueryRow(`SELECT c.parent_task_id FROM po_child_receipt_corrections c
		JOIN jobs previous ON previous.id=c.review_job_id AND previous.id=? AND previous.task_id=c.task_id
			AND previous.kind='review' AND previous.status='completed' AND previous.diagnostic=? AND previous.source_id=?
		JOIN jobs failed ON failed.id=? AND failed.source_id=c.source_id AND failed.task_id=c.task_id
			AND failed.project_id=previous.project_id AND failed.agent_id=previous.agent_id
		JOIN po_work_items item ON item.child_task_id=c.task_id AND item.parent_task_id=c.parent_task_id
		WHERE c.source_id=? AND c.task_id=? AND failed.project_id=? AND failed.agent_id=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id IN (failed.id,previous.id))
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=c.task_id AND other.id<>failed.id
			AND (other.rowid>failed.rowid OR other.status IN ('pending','submitted','running','uncertain')))
		AND NOT EXISTS(SELECT 1 FROM po_followups later WHERE later.trigger_id=? AND later.phase='review' AND later.ordinal>1)
		AND NOT EXISTS(SELECT 1 FROM messages later JOIN messages receipt ON receipt.id=?
			WHERE later.task_id=c.task_id AND later.seq>receipt.seq AND later.sender=? AND later.recipient IN (?,later.sender) AND later.role='po')`,
		f.trigger, (&childPlanningConflictError{}).Error(), f.review, j.ID, j.Source, j.Task, j.Project, j.Agent, f.trigger, f.review, j.Agent, root).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	assignment, err := s.poAssignmentSource(tx, j, j.Agent)
	if errors.Is(err, errWorkflow) {
		return false, nil
	}
	if err != nil || assignment != f.assignment {
		return false, err
	}
	if len(result.Actions) == 1 {
		accept := result.Actions[0]
		worker, err := activeReviewWorker(tx, j, j.Agent)
		if errors.Is(err, errWorkflow) {
			return false, nil
		}
		if err != nil || accept.Type != "accept_result" || (accept.Recipient != "" && accept.Recipient != worker) {
			return false, err
		}
	}
	checkProof := func() (bool, error) {
		proof, ok, err := s.independentReviewReceipt(tx, j)
		return ok && proof.parent == parent && proof.receipt == f.review, err
	}
	if historical {
		if _, err := tx.Exec(`SAVEPOINT incomplete_receipt`); err != nil {
			return false, err
		}
		updated, err := tx.Exec(`UPDATE tasks SET status='review' WHERE id=? AND owner_id=? AND status='blocked'`, j.Task, j.Agent)
		if err != nil {
			return false, err
		}
		n, err := updated.RowsAffected()
		if err != nil {
			return false, err
		}
		valid, err := s.validIndependentReview(tx, j)
		if err != nil {
			return false, err
		}
		bound, err := checkProof()
		if err != nil {
			return false, err
		}
		if n != 1 || !valid || !bound {
			if _, err := tx.Exec(`ROLLBACK TO incomplete_receipt`); err != nil {
				return false, err
			}
			_, err = tx.Exec(`RELEASE incomplete_receipt`)
			return false, err
		}
		if _, err := tx.Exec(`RELEASE incomplete_receipt`); err != nil {
			return false, err
		}
	} else if ok, err := checkProof(); err != nil || !ok {
		return false, err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return false, err
	}
	f.ordinal++
	source := newID()
	if err := addMessage(tx, source, "service", po.ID, "system", "Continue the exact worker receipt without repeating prior effects.", j.Project, j.Task); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,note_id,review_id) VALUES(?,?,?,?,?,?,?)`, source, f.trigger, f.ordinal, f.phase, f.assignment, nullIfEmpty(f.note), f.review); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO po_child_receipt_corrections(source_id,task_id,review_job_id,parent_task_id) VALUES(?,?,?,?)`, source, j.Task, j.ID, parent); err != nil {
		return false, err
	}
	err = s.enqueue(tx, po, j.Project, j.Task, source, "po_followup", "Prior receipt correction did not return the required structured decision and report. This is the second and final automatic correction. Review only the pinned worker receipt. If accepting it, return structured accept_result followed by a report to Root, with optional report_progress. Text alone does not complete a receipt review. Do not dispatch staff or work, re-run work, submit attachments, or presume acceptance.", j.ID)
	return err == nil, err
}

func (s *Service) reconcileIncompleteReceiptCorrections(tx *sql.Tx, project string) error {
	rows, err := querySlice(tx, `SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.status,j.request
		FROM jobs j JOIN po_child_receipt_corrections c ON c.source_id=j.source_id AND c.task_id=j.task_id
		JOIN po_followups f ON f.source_id=j.source_id AND f.phase='review' AND f.ordinal=1
		JOIN independent_review_workspaces isolated ON isolated.job_id=j.id
		JOIN tasks t ON t.id=j.task_id AND t.status='blocked'
		WHERE (?='' OR j.project_id=?) AND j.kind='po_followup' AND j.status='completed' AND j.diagnostic=?
		AND NOT EXISTS(SELECT 1 FROM po_followups later WHERE later.trigger_id=f.trigger_id AND later.phase='review' AND later.ordinal>1)
		ORDER BY j.rowid`, func(rows *sql.Rows) (rawJob, error) { return scanJob(rows) }, project, project, incompleteReceiptDiagnostic)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		if err := raw.decodeRequest(); err != nil {
			continue
		}
		var payload []byte
		if err := tx.QueryRow(`SELECT result FROM jobs WHERE id=?`, raw.ID).Scan(&payload); err != nil {
			return err
		}
		result, err := decodePersistedResult(payload)
		if err != nil {
			continue
		}
		if _, err := s.retryIncompleteReceipt(tx, raw.job, result, true); err != nil {
			return err
		}
	}
	return nil
}
