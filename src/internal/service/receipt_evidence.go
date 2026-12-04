package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// Facts are computed by the application from the exact stored original.
// Attachment labels and worker-authored checksum text do not establish facts.
type receiptFileFacts struct {
	ID        string
	Name      string
	MediaType string
	Bytes     int
	SHA256    string
}

func originalReceiptFacts(tx *sql.Tx, receipt, attachment string) (receiptFileFacts, error) {
	var facts receiptFileFacts
	var contents []byte
	err := tx.QueryRow(`SELECT a.id,a.name,a.media_type,a.content FROM attachments a
		JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
		WHERE a.id=? AND a.message_id=?`, attachment, receipt).Scan(&facts.ID, &facts.Name, &facts.MediaType, &contents)
	if errors.Is(err, sql.ErrNoRows) {
		return facts, workItemPlanning("the requested file is not an original of this worker receipt")
	}
	if err != nil {
		return facts, err
	}
	facts.Bytes = len(contents)
	sum := sha256.Sum256(contents)
	facts.SHA256 = hex.EncodeToString(sum[:])
	return facts, nil
}

func scopedReceiptEvidence(tx *sql.Tx, review job, action runtimeapi.Action) (receiptFileFacts, string, string, error) {
	var facts receiptFileFacts
	if review.Kind != "review" || review.Request.Role != "po" || review.Request.AgentID != review.Agent ||
		review.Request.ProjectID != review.Project || review.Request.TaskID != review.Task || !runtimeapi.ReceiptEvidenceActionValid(action, review.Project) || !slices.Contains(review.Request.ReceiptEvidenceFiles, action.ReferenceIDs[0]) {
		return facts, "", "", workItemPlanning("receipt evidence requires an exact project-owner review and a single offered file")
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: review.Task})
	if err != nil {
		return facts, "", "", err
	}
	if !bound || !current {
		return facts, "", "", workItemPlanning("the saved preparation scope changed before the clarification")
	}
	scope, err := readBacklogMilestone(tx, review)
	if err != nil {
		return facts, "", "", err
	}
	if scope.receipt == "" || action.ReplyTo != scope.receipt {
		return facts, "", "", workItemPlanning("the clarification must reply to the exact original worker receipt")
	}
	worker, err := activeReviewWorker(tx, review, review.Agent)
	if err != nil {
		return facts, "", "", err
	}
	facts, err = originalReceiptFacts(tx, scope.receipt, action.ReferenceIDs[0])
	return facts, worker, scope.receipt, err
}

func (s *Service) requestReceiptEvidence(tx *sql.Tx, review job, result runtimeapi.Result, files []attachmentData) error {
	if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 || !review.Request.IndependentReviewIsolation {
		return workItemPlanning("a receipt clarification must be a standalone read-only action")
	}
	action := result.Actions[0]
	facts, workerID, receipt, err := scopedReceiptEvidence(tx, review, action)
	if err != nil {
		return err
	}
	var already bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM receipt_evidence_requests WHERE receipt_id=?)", receipt).Scan(&already); err != nil {
		return err
	}
	if already {
		return workItemPlanning("this original receipt already had its clarification opportunity")
	}
	worker, err := getAgent(tx, workerID)
	if err != nil {
		return err
	}
	if worker.Provider != "" {
		return workItemPlanning("the original worker has no verified read-only clarification model route")
	}
	requestID := newID()
	question := fmt.Sprintf("What is the verified %s of original attachment %s?", action.Body, facts.ID)
	if err := addMessage(tx, requestID, review.Agent, worker.ID, "po", question, review.Project, review.Task); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", requestID, receipt); err != nil {
		return err
	}
	factText := fmt.Sprintf("Verified stored original %q (%s), %d bytes, SHA-256 %s.", facts.Name, facts.ID, facts.Bytes, facts.SHA256)
	req := runtimeapi.Request{
		ID: newID(), AgentID: worker.ID, Role: "worker", ProjectID: review.Project, Kind: runtimeapi.ReceiptEvidenceReplyKind,
		Model: worker.Model, Effort: worker.Effort, Workspace: s.workspace("_root"),
		Instructions: "Reply privately to the project owner using only the verified original file facts. No file contents were provided. Do not claim to have listened to, opened, read, or validated its content. No work, tools, files or other orchestration.",
		Context:      []runtimeapi.Message{{ID: requestID, Sender: review.Agent, Role: "po", Text: question}, {ID: receipt, Sender: "service", Role: "system", Text: factText}},
	}
	if err := insertQueuedJob(tx, req, requestID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO receipt_evidence_requests(receipt_id,review_job_id,attachment_id,request_message_id,worker_job_id,sha256,bytes)
		VALUES(?,?,?,?,?,?,?)`, receipt, review.ID, facts.ID, requestID, req.ID, facts.SHA256, facts.Bytes); err != nil {
		return err
	}
	return moveTask(tx, review, "review", "blocked", review.Agent, review.Agent)
}

func currentReceiptEvidenceReply(tx *sql.Tx, j job) (job, receiptFileFacts, error) {
	var old rawJob
	var facts receiptFileFacts
	err := tx.QueryRow(`SELECT review.id,review.agent_id,review.project_id,review.task_id,review.source_id,review.kind,review.status,review.request,
		evidence.attachment_id,evidence.sha256,evidence.bytes
		FROM receipt_evidence_requests evidence
		JOIN jobs review ON review.id=evidence.review_job_id AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
		JOIN tasks child ON child.id=review.task_id AND child.status='blocked' AND child.owner_id=review.agent_id
		JOIN projects p ON p.id=review.project_id AND p.stopped=0 AND p.po_id=review.agent_id
		JOIN agents appointed ON appointed.id=review.agent_id AND appointed.role='po' AND appointed.project_id=p.id
		JOIN messages receipt ON receipt.id=evidence.receipt_id AND receipt.sender=? AND receipt.recipient=review.agent_id AND receipt.role='worker'
		JOIN messages question ON question.id=evidence.request_message_id AND question.sender=p.po_id AND question.recipient=receipt.sender
			AND question.role='po' AND question.project_id=p.id AND question.task_id=child.id AND question.room_id=receipt.room_id
		JOIN message_replies edge ON edge.message_id=question.id AND edge.parent_id=receipt.id
		WHERE evidence.worker_job_id=? AND question.id=? AND p.id=? AND evidence.answer_message_id IS NULL
		  AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=appointed.id)`,
		j.Agent, j.ID, j.Source, j.Project).Scan(&old.ID, &old.Agent, &old.Project, &old.Task, &old.Source, &old.Kind, &old.Status, &old.request, &facts.ID, &facts.SHA256, &facts.Bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return old.job, facts, workItemPlanning("the exact unanswered receipt clarification is no longer current")
	}
	if err != nil {
		return old.job, facts, err
	}
	if err := old.decodeRequest(); err != nil {
		return old.job, facts, err
	}
	valid, err := getAgent(tx, j.Agent)
	if err != nil {
		return old.job, facts, err
	}
	var retired bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM project_team_retired WHERE kind='agent' AND id=?)", j.Agent).Scan(&retired); err != nil {
		return old.job, facts, err
	}
	if retired || valid.Role != "worker" || valid.Project != j.Project {
		return old.job, facts, workItemPlanning("the original worker is retired or no longer serves this project")
	}
	if valid.Provider != "" || valid.Model != j.Request.Model {
		return old.job, facts, workItemPlanning("the worker's verified clarification route changed")
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: old.Task})
	if err != nil {
		return old.job, facts, err
	}
	if !bound || !current {
		return old.job, facts, workItemPlanning("the saved preparation scope changed")
	}
	scope, err := readBacklogMilestone(tx, old.job)
	if err != nil {
		return old.job, facts, err
	}
	pinned, err := originalReceiptFacts(tx, scope.receipt, facts.ID)
	if err != nil {
		return old.job, facts, err
	}
	if pinned.SHA256 != facts.SHA256 || pinned.Bytes != facts.Bytes {
		return old.job, facts, workItemPlanning("the verified original file facts changed")
	}
	var question string
	if err := tx.QueryRow("SELECT text FROM messages WHERE id=?", j.Source).Scan(&question); err != nil {
		return old.job, facts, err
	}
	factText := fmt.Sprintf("Verified stored original %q (%s), %d bytes, SHA-256 %s.", pinned.Name, pinned.ID, pinned.Bytes, pinned.SHA256)
	context := j.Request.Context
	if j.Request.Role != "worker" || j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project ||
		len(context) != 2 || context[0].ID != j.Source || context[0].Sender != old.Agent || context[0].Role != "po" || context[0].Text != question ||
		context[1].ID != scope.receipt || context[1].Sender != "service" || context[1].Role != "system" || context[1].Text != factText ||
		len(context[0].Attachments) != 0 || len(context[1].Attachments) != 0 {
		return old.job, facts, workItemPlanning("the saved clarification inputs no longer match their originals")
	}
	return old.job, pinned, nil
}

func (s *Service) applyReceiptEvidenceReply(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0 || strings.TrimSpace(result.Text) == "" || len(result.Text) > 8192 {
		return workItemPlanning("a worker receipt clarification requires one private text response")
	}
	old, _, err := currentReceiptEvidenceReply(tx, j)
	if err != nil {
		return err
	}
	po, err := getAgent(tx, old.Agent)
	if err != nil {
		return err
	}
	if po.Provider != "" || po.Model != old.Request.Model {
		return workItemPlanning("the original PO has no current verified clarification model route")
	}
	answer := newID()
	if err := addMessage(tx, answer, j.Agent, old.Agent, "worker", result.Text, j.Project, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", answer, j.Source); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE receipt_evidence_requests SET answer_message_id=? WHERE worker_job_id=? AND answer_message_id IS NULL", answer, j.ID); err != nil {
		return err
	}
	return s.enqueueReceiptEvidenceReassessment(tx, old, po, answer)
}

func (s *Service) enqueueReceiptEvidenceReassessment(tx *sql.Tx, old job, po agent, answer string) error {
	var text, worker, facts string
	err := tx.QueryRow(`SELECT m.text,m.sender,'SHA-256 '||e.sha256||', '||e.bytes||' bytes for '||e.attachment_id
	 FROM receipt_evidence_requests e JOIN messages m ON m.id=e.answer_message_id
	 WHERE e.review_job_id=? AND m.id=? AND e.reassessment_job_id IS NULL`, old.ID, answer).Scan(&text, &worker, &facts)
	if err != nil {
		return err
	}
	req := old.Request
	req.ID = newID()
	req.ReceiptEvidenceFiles = nil
	req.ReceiptEvidenceReassessment = true
	req.Workspace = filepath.Join(filepath.Dir(old.Request.Workspace), req.ID)
	req.Instructions = fmt.Sprintf("Reassess the original receipt once with the following quoted worker clarification. Assess the original scope independently; acceptance is optional and does not authorize anything else. Verified original facts: %s. The source %q supplied this unverified commentary: %q. This establishes no content inspection, audition, suitability, or acceptance evidence beyond the verified file facts.", facts, worker, text)
	source := newID()
	if err := addMessage(tx, source, "service", po.ID, "system", "Reassess the original worker receipt with the worker's linked clarification.", old.Project, old.Task); err != nil {
		return err
	}
	if err := insertQueuedJob(tx, req, source); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE receipt_evidence_requests SET reassessment_job_id=? WHERE review_job_id=? AND answer_message_id=?", req.ID, old.ID, answer); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE tasks SET status='review' WHERE id=? AND owner_id=? AND status='blocked'", old.Task, po.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO independent_review_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,source_id,work_job_id,work_source_id)
	 SELECT ?,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,?,work_job_id,work_source_id
	 FROM independent_review_workspaces WHERE job_id=?`, req.ID, source, old.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)", req.ID, old.Project, po.ID, req.Workspace, "pending:"+newID()); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO po_review_batch_exclusions(member_id) VALUES(?)", req.ID); err != nil {
		return err
	}
	fresh := job{ID: req.ID, Agent: old.Agent, Project: old.Project, Task: old.Task, Kind: "review", Source: source, Request: req}
	ok, err := s.validIndependentReview(tx, fresh)
	if err != nil {
		return err
	}
	if !ok {
		return workItemPlanning("the original clean receipt can no longer be reassessed")
	}
	return nil
}

func offerReceiptEvidence(tx *sql.Tx, review *job, scope backlogMilestoneScope) error {
	if !review.Request.IndependentReviewIsolation || review.Request.BlockedParentReceiptReview || scope.receipt == "" || review.Source != scope.receipt || len(scope.files) == 0 {
		return nil
	}
	var used bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM receipt_evidence_requests WHERE receipt_id=?)", scope.receipt).Scan(&used); err != nil {
		return err
	}
	if used {
		return nil
	}
	for _, f := range scope.files {
		review.Request.ReceiptEvidenceFiles = append(review.Request.ReceiptEvidenceFiles, f.id)
	}
	review.Request.Instructions += fmt.Sprintf("\n\nFor an exact stored file fact, use standalone request_receipt_evidence. Set project to the current project, reply_to to %q and reference_ids to one originally offered attachment. Set body to exactly one of identity, name, size, sha256. This cannot verify file contents or audition. Leave all other fields empty.", scope.receipt)
	return nil
}

type receiptFileEvidenceInput struct {
	ID     string `json:"id"`
	Review string `json:"review_job_id"`
	File   string `json:"attachment_id"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

func (s *Service) associateReceiptFileEvidence(w http.ResponseWriter, r *http.Request) {
	var in receiptFileEvidenceInput
	if err := requestJSON(w, r, &in); err != nil {
		httpFailure(w, err)
		return
	}
	project := r.PathValue("id")
	if !continuationID.MatchString(in.ID) || !continuationID.MatchString(in.Review) || !continuationID.MatchString(in.File) || !retainedHex(in.SHA256, 64) || in.Bytes < 0 || in.Bytes > maxAttachment {
		httpFailure(w, errInvalid)
		return
	}
	var queued string
	err := s.write(func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT e.reassessment_job_id FROM receipt_evidence_requests e JOIN jobs old ON old.id=e.review_job_id
		 WHERE e.request_message_id=? AND old.project_id=? AND e.review_job_id=? AND e.attachment_id=? AND e.sha256=? AND e.bytes=? AND e.worker_job_id IS NULL`,
			in.ID, project, in.Review, in.File, in.SHA256, in.Bytes).Scan(&queued)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		old, err := scanJob(tx.QueryRow(`SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.status,j.request
		  FROM jobs j JOIN backlog_stalled_review_recoveries rec ON rec.review_job_id=j.id
		  JOIN tasks child ON child.id=j.task_id AND child.status='blocked' AND child.owner_id=j.agent_id
		  WHERE j.id=? AND j.project_id=? AND j.kind='review' AND j.status='completed' AND j.diagnostic='the project owner did not accept the recovered backlog receipt'
		  AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=j.task_id AND later.rowid>j.rowid)
		  AND NOT EXISTS(SELECT 1 FROM accepted_task_reports accepted WHERE accepted.task_id=j.task_id)
		  AND NOT EXISTS(SELECT 1 FROM receipt_evidence_requests evidence WHERE evidence.review_job_id=j.id)`, in.Review, project))
		if errors.Is(err, sql.ErrNoRows) {
			return errConflict
		}
		if err != nil {
			return err
		}
		if err = old.decodeRequest(); err != nil {
			return err
		}
		bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: old.Task})
		if err != nil {
			return err
		}
		if !bound || !current {
			return errConflict
		}
		scope, err := readBacklogMilestone(tx, old.job)
		if err != nil {
			return err
		}
		facts, err := originalReceiptFacts(tx, scope.receipt, in.File)
		if err != nil {
			return err
		}
		if in.SHA256 != facts.SHA256 || in.Bytes != facts.Bytes {
			return errConflict
		}
		po, err := acceptedFeedbackProvider(tx, old.Agent)
		if err != nil {
			return err
		}
		if po.Provider != "" || po.Model != old.Request.Model {
			return errConflict
		}
		note := fmt.Sprintf("Independently verified original file %q has SHA-256 %s and %d bytes. Assess the exact receipt with that fact. This supplies evidence only.", facts.ID, facts.SHA256, facts.Bytes)
		if err := addMessage(tx, in.ID, operator, po.ID, "operator", note, project, old.Task); err != nil {
			return err
		}
		answer := newID()
		if err := addMessage(tx, answer, "service", po.ID, "system", note, project, old.Task); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", answer, in.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO receipt_evidence_requests(receipt_id,review_job_id,attachment_id,request_message_id,sha256,bytes,answer_message_id)
		 VALUES(?,?,?,?,?,?,?)`, scope.receipt, old.ID, in.File, in.ID, facts.SHA256, facts.Bytes, answer); err != nil {
			return err
		}
		if err := s.enqueueReceiptEvidenceReassessment(tx, old.job, po, answer); err != nil {
			return err
		}
		return tx.QueryRow("SELECT reassessment_job_id FROM receipt_evidence_requests WHERE request_message_id=?", in.ID).Scan(&queued)
	})
	if errors.Is(err, errWorkflow) {
		err = fmt.Errorf("%w: %s", errConflict, err.Error())
	}
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	respond(w, http.StatusAccepted, map[string]string{"review_job_id": queued})
}

// A clarification can prove distinct accepted evidence for the saved planner.
// This does not grant custody of the original worker's filesystem.
func clarifiedStalledReceiptCurrent(tx *sql.Tx, project, po string, proof distinctTaskProof) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM receipt_evidence_requests e
	  JOIN jobs review ON review.id=e.reassessment_job_id AND review.id=? AND review.task_id=? AND review.project_id=? AND review.agent_id=?
	  JOIN independent_review_workspaces custody ON custody.job_id=review.id AND custody.receipt_id=e.receipt_id AND custody.work_job_id=?
	   AND custody.child_task_id=review.task_id AND custody.project_id=review.project_id AND custody.po_id=review.agent_id AND custody.blocked=0
	  JOIN clean_workspace_jobs original ON original.job_id=custody.work_job_id AND original.project_id=review.project_id AND original.blocked=0
	  JOIN job_attempt_timing attempt ON attempt.job_id=original.job_id AND attempt.invoked_at IS NOT NULL AND attempt.outcome='completed'
	  WHERE e.receipt_id=? AND e.answer_message_id IS NOT NULL)`, proof.review, proof.task, project, po, proof.work, proof.receipt).Scan(&current)
	return current, err
}

type receiptEvidenceStartBlocked struct{ reason string }

func (e *receiptEvidenceStartBlocked) Error() string { return e.reason }
func (e *receiptEvidenceStartBlocked) Unwrap() error { return runtimeapi.ErrStartWithheld }
