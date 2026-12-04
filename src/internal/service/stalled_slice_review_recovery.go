package service

import (
	"database/sql"
	"errors"
	"path/filepath"
)

// Recovery uses a new job and native session. The worker-authored source and
// old review remain immutable, with the original receipt linked here.
func stalledReviewReceiptSource(tx *sql.Tx, j job) (string, error) {
	if j.Kind != "review" {
		return j.Source, nil
	}
	var receipt string
	err := tx.QueryRow(`SELECT old.source_id FROM backlog_stalled_review_recoveries recovery
   JOIN jobs fresh ON fresh.id=recovery.review_job_id AND fresh.source_id=?
   JOIN jobs old ON old.id=recovery.failed_job_id AND old.project_id=fresh.project_id AND old.task_id=fresh.task_id
      AND old.agent_id=fresh.agent_id AND old.kind='review' AND old.status='completed' AND old.diagnostic=?
   WHERE fresh.id=? AND fresh.project_id=? AND fresh.task_id=? AND fresh.agent_id=?`,
		j.Source, rejectedBacklogFollowup, j.ID, j.Project, j.Task, j.Agent).Scan(&receipt)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`SELECT e.receipt_id FROM receipt_evidence_requests e
		 JOIN jobs previous ON previous.id=e.review_job_id AND previous.task_id=? AND previous.agent_id=? AND previous.project_id=?
		 JOIN jobs fresh ON fresh.id=e.reassessment_job_id AND fresh.source_id=?
		 JOIN messages answer ON answer.id=e.answer_message_id AND answer.recipient=previous.agent_id AND answer.project_id=previous.project_id
		 JOIN messages original ON original.id=e.receipt_id AND original.role='worker' AND original.project_id=previous.project_id AND original.task_id=previous.task_id
		 JOIN message_replies edge ON edge.message_id=answer.id AND edge.parent_id=e.request_message_id
		 JOIN messages question ON question.id=e.request_message_id AND question.project_id=previous.project_id AND question.task_id=previous.task_id
		 WHERE e.reassessment_job_id=? AND (
		   (e.worker_job_id IS NOT NULL AND answer.role='worker' AND answer.sender=original.sender AND question.sender=previous.agent_id AND question.recipient=original.sender)
		   OR (e.worker_job_id IS NULL AND answer.role='system' AND answer.sender='service' AND question.role='operator' AND question.sender='operator' AND question.recipient=previous.agent_id))`, j.Task, j.Agent, j.Project, j.Source, j.ID).Scan(&receipt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return j.Source, nil
	}
	return receipt, err
}

func (s *Service) reconcileStalledSliceReviewRecoveries(tx *sql.Tx, project string) error {
	failed, err := querySlice(tx, `SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.status,j.request
   FROM jobs j JOIN backlog_stall_preparation_rows slice ON slice.child_id=j.task_id
   JOIN tasks task ON task.id=j.task_id AND task.status='blocked' AND task.owner_id=j.agent_id
   JOIN independent_review_workspaces custody ON custody.job_id=j.id AND custody.receipt_id=j.source_id AND custody.blocked=0
   JOIN messages receipt ON receipt.id=j.source_id
   JOIN workflow_notices blocked ON blocked.event_key='blocked:'||j.id AND blocked.project_id=j.project_id
   WHERE (?='' OR j.project_id=?) AND j.kind='review' AND j.status='completed' AND j.diagnostic=? AND j.result IS NOT NULL
      AND (SELECT count(*) FROM job_attempt_timing a WHERE a.job_id=j.id)=1
      AND EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id AND a.invoked_at>0 AND a.returned_at>=a.invoked_at AND a.settled_at>=a.returned_at AND a.outcome='completed')
      AND NOT EXISTS(SELECT 1 FROM backlog_stalled_review_recoveries recovered WHERE recovered.failed_job_id=j.id OR recovered.review_job_id=j.id)
      AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=j.task_id)
   AND NOT EXISTS(SELECT 1 FROM messages later WHERE later.task_id=j.task_id AND later.sender=j.agent_id AND later.role='po' AND later.seq>receipt.seq)
      AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=j.task_id AND later.id<>j.id AND (later.rowid>j.rowid OR later.status IN ('pending','submitted','running','uncertain')))
   ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project, rejectedBacklogFollowup)
	if err != nil {
		return err
	}
	for _, old := range failed {
		if old.decodeRequest() != nil || !old.Request.IndependentReviewIsolation || old.Request.BlockedParentReceiptReview ||
			old.Request.Provider != "" || old.Request.ProviderID != "" || old.Request.Scratch != "" {
			continue
		}
		var raw []byte
		if err := tx.QueryRow("SELECT result FROM jobs WHERE id=?", old.ID).Scan(&raw); err != nil {
			return err
		}
		result, err := decodePersistedResult(raw)
		if err != nil || len(result.Attachments) != 0 || len(result.Actions) != 2 || result.Actions[0].Type != "accept_result" || result.Actions[1].Type != "report_progress" {
			continue
		}
		po, err := getAgent(tx, old.Agent)
		if err != nil {
			return err
		}
		if po.Role != "po" || po.Project != old.Project || po.Provider != "" || po.Model != old.Request.Model {
			continue
		}
		if err := s.enqueueStalledSliceReviewRecovery(tx, old.job, po); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) enqueueStalledSliceReviewRecovery(tx *sql.Tx, old job, po agent) error {
	bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: old.Task})
	if err != nil || !bound || !current {
		return err
	}
	if _, err = tx.Exec("SAVEPOINT stalled_receipt_retry"); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE tasks SET status='review' WHERE id=? AND owner_id=? AND status='blocked'", old.Task, old.Agent); err != nil {
		return err
	}
	valid, err := s.validIndependentReview(tx, old)
	if err != nil {
		return err
	}
	if !valid {
		if _, err = tx.Exec("ROLLBACK TO stalled_receipt_retry"); err != nil {
			return err
		}
		_, err = tx.Exec("RELEASE stalled_receipt_retry")
		return err
	}
	scope, err := readBacklogMilestone(tx, old)
	if err != nil {
		return err
	}
	if scope.receipt != old.Source {
		if _, err = tx.Exec("ROLLBACK TO stalled_receipt_retry"); err != nil {
			return err
		}
		_, err = tx.Exec("RELEASE stalled_receipt_retry")
		return err
	}
	req := old.Request
	req.ID = newID()
	req.Effort = po.Effort
	req.Workspace = filepath.Join(filepath.Dir(old.Request.Workspace), req.ID)
	req.Instructions = "Review the exact original worker assignment and receipt again. This is a new assessment. If supported, accept_result, with an optional report_progress for Root or an explicit final report. Report actions and attachments must stay within the exact supplied receipt. Never dispatch or replay work."
	source := newID()
	if err := addMessage(tx, source, "service", po.ID, "system", "Reassess the original worker receipt after the earlier review was rejected before application.", old.Project, old.Task); err != nil {
		return err
	}
	if err = insertQueuedJob(tx, req, source); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO backlog_stalled_review_recoveries(failed_job_id,review_job_id) VALUES(?,?)", old.ID, req.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO independent_review_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,source_id,work_job_id,work_source_id)
  SELECT ?,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,?,work_job_id,work_source_id
  FROM independent_review_workspaces WHERE job_id=?`, req.ID, source, old.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`,
		req.ID, old.Project, po.ID, req.Workspace, "pending:"+newID()); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO po_review_batch_exclusions(member_id) VALUES(?)", req.ID); err != nil {
		return err
	}
	fresh := job{ID: req.ID, Agent: old.Agent, Project: old.Project, Task: old.Task, Kind: "review", Source: source, Request: req}
	valid, err = s.validIndependentReview(tx, fresh)
	if err != nil {
		return err
	}
	if !valid {
		if _, err = tx.Exec("ROLLBACK TO stalled_receipt_retry"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("RELEASE stalled_receipt_retry")
	return err
}

// Preserve the fresh review result (including any reason supplied by the
// owner) and make the unaccepted child terminal for the stalled snapshot.
// A settled retry never produces another follow-up or loses the prior record.
func (s *Service) parkRecoveredSliceReview(tx *sql.Tx, j job, payload []byte, diagnostic string) error {
	if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND project_id=? AND owner_id=? AND status='review'`,
		j.Task, j.Project, j.Agent); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
		return err
	}
	if err := workflowNotice(tx, j.Project, "blocked:"+j.ID,
		"The fresh backlog receipt assessment did not accept the submitted deliverable. The original files and both review results remain available. Other eligible backlog work can continue."); err != nil {
		return err
	}
	return s.reconcileAfterCompletion(tx, j.Project)
}
