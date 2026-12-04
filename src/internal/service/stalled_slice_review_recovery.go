package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"agentchat/src/internal/runtimeapi"
)

const nativeStalledReviewRejected = "Native output contained an action outside the recorded role; inspect the result before any new run."
const legacyStalledReviewEvidenceSchema = "207baa6447179e3371613fd2ae25e57ec93bc7a333415b3ee49c6441fe19d1b6"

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
      AND old.agent_id=fresh.agent_id AND old.kind='review'
      AND ((old.status='completed' AND old.diagnostic=?) OR (old.status='uncertain' AND old.result IS NULL AND old.diagnostic=?
        AND EXISTS(SELECT 1 FROM independent_review_workspaces custody JOIN jobs fence ON fence.id=custody.uncertain_job_id
            AND fence.status='uncertain' AND fence.project_id=old.project_id AND fence.agent_id=old.agent_id
           JOIN persistent_workspace_jobs retained ON retained.job_id=fence.id AND retained.path=custody.uncertain_workspace_path
            AND retained.project_id=old.project_id AND retained.agent_id=old.agent_id
           WHERE NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE retired.kind='job' AND retired.id=fence.id)
            AND custody.job_id=old.id AND custody.blocked=0)
        AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE retired.kind='job' AND retired.id=old.id)))
   WHERE fresh.id=? AND fresh.project_id=? AND fresh.task_id=? AND fresh.agent_id=?`,
		j.Source, rejectedBacklogFollowup, nativeStalledReviewRejected, j.ID, j.Project, j.Task, j.Agent).Scan(&receipt)
	if errors.Is(err, sql.ErrNoRows) {
		err = upgradedStalledReceiptSource(tx, j).Scan(&receipt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = malformedStalledReceiptSource(tx, j).Scan(&receipt)
	}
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
   WHERE (?='' OR j.project_id=?) AND j.kind='review' AND (
     (j.status='completed' AND j.diagnostic=? AND j.result IS NOT NULL) OR
     (j.status='uncertain' AND j.result IS NULL AND j.diagnostic=?
      AND EXISTS(SELECT 1 FROM jobs fence JOIN persistent_workspace_jobs retained ON retained.job_id=fence.id
        AND retained.path=custody.uncertain_workspace_path AND retained.project_id=j.project_id AND retained.agent_id=j.agent_id
        WHERE fence.id=custody.uncertain_job_id AND fence.status='uncertain' AND fence.project_id=j.project_id AND fence.agent_id=j.agent_id
          AND fence.task_id<>j.task_id)
      AND EXISTS(SELECT 1 FROM clean_workspace_jobs clean WHERE clean.job_id=j.id AND clean.project_id=j.project_id
        AND clean.agent_id=j.agent_id AND clean.blocked=0 AND clean.identity<>'' AND clean.identity NOT LIKE 'pending:%')
      AND NOT EXISTS(SELECT 1 FROM persistent_workspace_jobs retained WHERE retained.job_id=j.id)))
      AND (SELECT count(*) FROM job_attempt_timing a WHERE a.job_id=j.id)=1
      AND EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id AND a.invoked_at>0 AND a.returned_at>=a.invoked_at AND a.settled_at>=a.returned_at AND a.outcome=j.status)
      AND NOT EXISTS(SELECT 1 FROM backlog_stalled_review_recoveries recovered WHERE recovered.failed_job_id=j.id OR recovered.review_job_id=j.id)
      AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=j.task_id)
   AND NOT EXISTS(SELECT 1 FROM messages later WHERE later.task_id=j.task_id AND later.sender=j.agent_id AND later.role='po' AND later.seq>receipt.seq)
      AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=j.task_id AND later.id<>j.id AND (later.rowid>j.rowid OR later.status IN ('pending','submitted','running','uncertain')))
   ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project, rejectedBacklogFollowup, nativeStalledReviewRejected)
	if err != nil {
		return err
	}
	for _, old := range failed {
		if old.decodeRequest() != nil || !old.Request.IndependentReviewIsolation || old.Request.BlockedParentReceiptReview ||
			old.Request.Provider != "" || old.Request.ProviderID != "" || old.Request.Scratch != "" {
			continue
		}
		var references []string
		var needsContent bool
		if old.Status == "uncertain" {
			references = s.legacyStalledReviewReferenceRejection(old.job)
			if len(references) == 0 {
				continue
			}
			var workspaceRoot string
			var exact bool
			if err := tx.QueryRow(`SELECT project.path,clean.path=?
			 FROM persistent_project_workspaces project JOIN clean_workspace_jobs clean ON clean.job_id=?
			 WHERE project.project_id=?`, old.Request.Workspace, old.ID, old.Project).Scan(&workspaceRoot, &exact); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if !exact || old.Request.Workspace != filepath.Join(workspaceRoot, "clean", old.ID) {
				continue
			}
		} else {
			var raw []byte
			if err := tx.QueryRow("SELECT result FROM jobs WHERE id=?", old.ID).Scan(&raw); err != nil {
				return err
			}
			result, err := decodePersistedResult(raw)
			if err != nil {
				continue
			}
			needsContent = stalledReceiptProgressOnly(old.job, result)
			if !needsContent && (len(result.Attachments) != 0 || len(result.Actions) != 2 || result.Actions[0].Type != "accept_result" || result.Actions[1].Type != "report_progress") {
				continue
			}
		}
		po, err := getAgent(tx, old.Agent)
		if err != nil {
			return err
		}
		if po.Role != "po" || po.Project != old.Project || po.Provider != "" || po.Model != old.Request.Model {
			continue
		}
		if err := s.enqueueStalledSliceReviewRecovery(tx, old.job, po, references, needsContent, "", ""); err != nil {
			return err
		}
	}
	return s.reconcileStalledReceiptRevisionUpgrades(tx, project)
}

// This journal is proof of decoder rejection before service apply. Its
// rejected proposal is inspected only to identify the narrow schema defect.
// The replacement receives the original authorized receipt, never this output.
func (s *Service) legacyStalledReviewReferenceRejection(old job) []string {
	if !continuationID.MatchString(old.ID) || old.Request.ReceiptEvidenceReassessment || len(old.Request.ReceiptEvidenceFiles) == 0 {
		return nil
	}
	dir := filepath.Join(s.dir, "codex", fmt.Sprintf("%x", sha256.Sum256([]byte(old.ID))))
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	for _, name := range []string{"complete", "retryable", "execution"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	read := func(name string, limit int64) []byte {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > limit {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		return data
	}
	intent, err := hex.DecodeString(string(read("intent", 64)))
	if err != nil || len(intent) != sha256.Size ||
		string(read("validation", 23)) != preApplyRejections[nativeStalledReviewRejected] ||
		fmt.Sprintf("%x", sha256.Sum256(read("schema.json", 2048))) != legacyStalledReviewEvidenceSchema {
		return nil
	}
	r, err := decodePersistedResult(read("result.json", 64<<10))
	if err != nil || len(r.Attachments) != 0 || len(r.Actions) != 2 {
		return nil
	}
	accept, followup := r.Actions[0], r.Actions[1]
	if accept.Type != "accept_result" || accept.Recipient != "" {
		return nil
	}
	var references []string
	switch {
	case followup.Type == "report_progress" && (followup.Recipient == "" || followup.Recipient == root) && len(followup.ReferenceIDs) == 0:
		references = accept.ReferenceIDs
	case followup.Type == "report" && followup.Recipient == root && len(accept.ReferenceIDs) == 0:
		references = followup.ReferenceIDs
	default:
		return nil
	}
	if len(references) == 0 || len(references) > 32 {
		return nil
	}
	seen := make(map[string]bool, len(references))
	for _, file := range references {
		if seen[file] || !continuationID.MatchString(file) || !slices.Contains(old.Request.ReceiptEvidenceFiles, file) {
			return nil
		}
		seen[file] = true
	}
	for _, action := range r.Actions {
		if action.Project != old.Project || len(action.DependsOn) != 0 {
			return nil
		}
		action.Type, action.Project, action.Title, action.Body, action.Recipient = "", "", "", "", ""
		action.DependsOn, action.ReferenceIDs = nil, nil
		if !reflect.DeepEqual(action, runtimeapi.Action{}) {
			return nil
		}
	}
	return references
}

func (s *Service) enqueueStalledSliceReviewRecovery(tx *sql.Tx, old job, po agent, references []string, needsContent bool, upgradeReceipt, malformedReceipt string) error {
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
	expected := old.Source
	if upgradeReceipt != "" {
		expected = upgradeReceipt
	}
	exact := scope.receipt == expected
	for _, id := range references {
		exact = exact && slices.ContainsFunc(scope.files, func(file backlogMilestoneFile) bool { return file.id == id })
	}
	if malformedReceipt != "" {
		expected = malformedReceipt
		exact = scope.receipt == expected
	}
	needsRevision := upgradeReceipt != "" || malformedReceipt != ""
	if exact && needsContent {
		content, err := projectStalledReceiptContent(tx, &old.Request, scope, false)
		if err != nil {
			return err
		}
		if !content {
			needsContent = false
			for _, message := range old.Request.Context {
				if message.ID == scope.receipt && slices.ContainsFunc(message.Attachments, func(ref runtimeapi.AttachmentRef) bool { return ref.InlineText != nil }) {
					needsRevision = true
				}
			}
			exact = needsRevision
		}
	}
	if !exact {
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
	req.ReceiptEvidenceFiles = nil
	req.ReceiptRevision = nil
	req.StalledReceiptDecision = false
	req.StalledReceiptHistory = ""
	req.StalledReceiptRecovery = runtimeapi.StalledReceiptRecoveryStandard
	req.Instructions = "Review the exact original worker assignment and receipt again. This is a new assessment. If supported, accept_result, with an optional report_progress for Root or an explicit final report. Report actions and attachments must stay within the exact supplied receipt. Never dispatch or replay work."
	if needsContent || needsRevision {
		req.StalledReceiptRecovery = runtimeapi.StalledReceiptRecoveryPrivate
	}
	if needsContent {
		req.Instructions = stalledReceiptContentRecovery
	} else if needsRevision {
		req.Instructions = stalledReceiptRevisionRecovery
	}
	source := newID()
	if err := addMessage(tx, source, "service", po.ID, "system", "Reassess the original worker receipt after the earlier review was rejected before application.", old.Project, old.Task); err != nil {
		return err
	}
	if err = insertQueuedJob(tx, req, source); err != nil {
		return err
	}
	if malformedReceipt != "" {
		_, err = tx.Exec(`INSERT INTO stalled_receipt_disposition_retries(receipt_id,rejected_review_id,review_job_id) VALUES(?,?,?)`, malformedReceipt, old.ID, req.ID)
	} else if upgradeReceipt != "" {
		_, err = tx.Exec("INSERT INTO stalled_receipt_revision_upgrades(legacy_review_job_id,original_receipt_id,review_job_id) VALUES(?,?,?)",
			old.ID, upgradeReceipt, req.ID)
	} else {
		_, err = tx.Exec("INSERT INTO backlog_stalled_review_recoveries(failed_job_id,review_job_id) VALUES(?,?)", old.ID, req.ID)
	}
	if err != nil {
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
	if valid && needsRevision {
		_, valid, err = s.currentStalledRevisionScope(tx, fresh)
		if err != nil {
			return err
		}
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
		"The project owner did not accept this backlog receipt. The original files and recorded review remain available. Other eligible backlog work can continue."); err != nil {
		return err
	}
	return s.reconcileAfterCompletion(tx, j.Project)
}
