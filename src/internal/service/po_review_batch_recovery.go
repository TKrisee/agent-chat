package service

import (
	"agentchat/src/internal/runtimeapi"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type reviewBatchRecoveryIDs struct {
	request, leader, member, receipt, task string
}

func (s *Service) recoverReviewBatchMember(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 4 || !continuationID.MatchString(r.PathValue("id")) {
		httpFailure(w, fmt.Errorf("%w: exact batch recovery identifiers required", errInvalid))
		return
	}
	for _, field := range []string{"id", "leader", "member", "receipt"} {
		if len(r.PostForm[field]) != 1 || !continuationID.MatchString(r.PostForm.Get(field)) {
			httpFailure(w, fmt.Errorf("%w: exact batch recovery identifiers required", errInvalid))
			return
		}
	}
	ids := reviewBatchRecoveryIDs{
		request: r.PostForm.Get("id"),
		leader:  r.PostForm.Get("leader"),
		member:  r.PostForm.Get("member"),
		receipt: r.PostForm.Get("receipt"),
		task:    r.PathValue("id"),
	}
	if err := s.applySavedReviewBatchMember(r.Context(), ids); err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Service) applySavedReviewBatchMember(ctx context.Context, ids reviewBatchRecoveryIDs) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	var prior reviewBatchRecoveryIDs
	err := s.db.QueryRow(`SELECT COALESCE(a.leader_id,''),COALESCE(a.member_id,''),COALESCE(j.source_id,''),COALESCE(j.task_id,'')
		FROM messages m LEFT JOIN po_review_batch_recoveries a ON a.request_id=m.id LEFT JOIN jobs j ON j.id=a.member_id WHERE m.id=?`, ids.request).
		Scan(&prior.leader, &prior.member, &prior.receipt, &prior.task)
	if err == nil {
		prior.request = ids.request
		if prior == ids {
			return nil
		}
		return fmt.Errorf("%w: recovery request already used", errConflict)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.updateDrain != nil || !s.runtimeReady() {
		return fmt.Errorf("%w: review recovery is unavailable while the runtime is preparing or updating", errConflict)
	}
	if err := requireCurrentRow(s.db, "task", ids.task); err != nil {
		return err
	}
	if err := requireCurrentRow(s.db, "job", ids.leader); err != nil {
		return err
	}
	runner, ok := s.runtimeSetup().(runtimeapi.Runner)
	if !ok {
		return fmt.Errorf("%w: native batch journal verification is unavailable", errConflict)
	}
	var leaderRequest, leaderResult []byte
	var state, diagnostic, po, project, leaderTask string
	err = s.db.QueryRow(`SELECT l.request,l.result,l.status,COALESCE(l.diagnostic,''),l.agent_id,l.project_id,l.task_id
		FROM po_review_batch_members b JOIN jobs l ON l.id=b.leader_id JOIN jobs m ON m.id=b.member_id
		WHERE l.id=? AND m.id=? AND m.task_id=? AND m.source_id=? AND l.kind='po_review_batch'
		AND m.kind='review' AND m.status='pending' AND m.result IS NULL AND m.agent_id=l.agent_id AND m.project_id=l.project_id`,
		ids.leader, ids.member, ids.task, ids.receipt).Scan(&leaderRequest, &leaderResult, &state, &diagnostic, &po, &project, &leaderTask)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: exact fenced review and worker receipt are unavailable", errConflict)
	}
	if err != nil {
		return err
	}
	if state != "completed" || diagnostic != "" {
		return fmt.Errorf("%w: batch has no completed journal result, so this member still needs reconciliation", errConflict)
	}
	var req runtimeapi.Request
	result, resultErr := decodePersistedResult(leaderResult)
	if json.Unmarshal(leaderRequest, &req) != nil || resultErr != nil ||
		req.ID != ids.leader || req.AgentID != po || req.ProjectID != project || req.TaskID != leaderTask || req.Role != "po" || req.Kind != "po_review_batch" {
		return fmt.Errorf("%w: saved batch identity or result is invalid; member remains fenced", errConflict)
	}
	pinned := 0
	for _, item := range req.ReviewBatch {
		if item.JobID == ids.member || item.TaskID == ids.task || item.ReceiptID == ids.receipt {
			if item.JobID != ids.member || item.TaskID != ids.task || item.ReceiptID != ids.receipt {
				return fmt.Errorf("%w: the batch does not pin this exact member and receipt", errConflict)
			}
			pinned++
		}
	}
	actions, valid := reviewBatchActions(req.ReviewBatch, result)
	if !valid {
		return fmt.Errorf("%w: saved batch actions exceed the review scope; member remains fenced", errConflict)
	}
	pair, valid := savedReviewBatchPair(actions[ids.task], project)
	if pinned != 1 || !valid {
		return fmt.Errorf("%w: there is no complete saved receipt-only decision for this member; reconcile the original receipt and any uncertain effects", errConflict)
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	native, nativeState, err := runner.Recover(verifyCtx, req)
	nativePayload, encodeErr := json.Marshal(native)
	if err != nil || nativeState != runtimeapi.Completed || encodeErr != nil || !bytes.Equal(nativePayload, leaderResult) {
		return fmt.Errorf("%w: saved batch result could not be verified against its completed native journal; member remains fenced", errConflict)
	}
	err = s.write(func(tx *sql.Tx) error {
		member, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j
			WHERE j.id=? AND j.agent_id=? AND j.project_id=? AND j.task_id=? AND j.source_id=?
			AND j.kind='review' AND j.status='pending' AND j.result IS NULL
			AND EXISTS(SELECT 1 FROM po_review_batch_members b JOIN jobs l ON l.id=b.leader_id
				WHERE b.member_id=j.id AND l.id=? AND l.status='completed' AND l.request=? AND l.result=?)
			AND EXISTS(SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
				JOIN agents owner ON owner.id=p.po_id AND owner.project_id=p.id AND owner.role='po'
				JOIN po_work_items i ON i.child_task_id=t.id
				JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=p.id AND parent.owner_id=p.po_id AND parent.status='assigned'
				WHERE t.id=j.task_id AND t.project_id=j.project_id AND t.owner_id=j.agent_id AND t.status='review'
				AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (t.id,parent.id) AND h.status='active')
				AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (t.id,parent.id) AND a.status='pending')
				AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=t.id AND x.id<>j.id AND x.status IN ('pending','submitted','running','uncertain'))
				AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=parent.id AND x.status='uncertain'
					AND NOT EXISTS(SELECT 1 FROM scope_draft_confirmations c WHERE c.task_id=parent.id AND c.review_job_id=x.id))
				AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE
					(r.kind='task' AND r.id IN (t.id,parent.id)) OR (r.kind='agent' AND r.id=j.agent_id) OR (r.kind='job' AND r.id=j.id)))`,
			ids.member, po, project, ids.task, ids.receipt, ids.leader, leaderRequest, leaderResult))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: review binding or eligibility changed; member remains fenced", errConflict)
		}
		if err != nil {
			return err
		}
		if json.Unmarshal(member.request, &member.Request) != nil ||
			member.Request.ID != member.ID || member.Request.AgentID != po || member.Request.Role != "po" ||
			member.Request.ProjectID != project || member.Request.TaskID != ids.task || member.Request.Kind != "review" {
			return fmt.Errorf("%w: original review request no longer matches this member", errConflict)
		}
		worker, err := activeReviewWorker(tx, member.job, po)
		if errors.Is(err, errWorkflow) {
			return fmt.Errorf("%w: the original receipt is no longer current", errConflict)
		}
		if err != nil {
			return err
		}
		if err := requireCurrentRow(tx, "agent", worker); err != nil {
			return err
		}
		owner, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		protected, err := reviewBatchHasPrivateOperatorInput(tx, req, owner)
		if err != nil {
			return err
		}
		if protected {
			return fmt.Errorf("%w: protected operator input was found for this batch; member remains fenced", errConflict)
		}
		text := fmt.Sprintf("The operator authorized applying the saved receipt review from batch %s for review job %s using worker receipt %s.", ids.leader, ids.member, ids.receipt)
		if err := addMessage(tx, ids.request, "service", po, "system", text, project, ids.task); err != nil {
			return err
		}
		if err := s.applyResult(tx, member.job, pair, nil); errors.Is(err, errWorkflow) {
			return fmt.Errorf("%w: the saved receipt review no longer passes current review rules", errConflict)
		} else if err != nil {
			return err
		}
		payload, err := json.Marshal(pair)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=NULL WHERE id=?`, payload, ids.member); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM po_review_batch_members WHERE leader_id=? AND member_id=?`, ids.leader, ids.member); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO po_review_batch_recoveries(request_id,leader_id,member_id) VALUES(?,?,?)`, ids.request, ids.leader, ids.member)
		return err
	})
	if err == nil {
		s.signal()
	}
	return err
}

func reviewBatchHasPrivateOperatorInput(tx *sql.Tx, req runtimeapi.Request, po agent) (bool, error) {
	// Use the leader's pinned input, even after an accepted sibling leaves the batch membership table.
	for _, item := range req.ReviewBatch {
		member := job{
			Project: req.ProjectID,
			Task:    item.TaskID,
			Source:  item.ReceiptID,
			Request: runtimeapi.Request{Context: item.Context},
		}
		protected, err := poHasPrivateOperatorInput(tx, member, po)
		if protected || err != nil {
			return protected, err
		}
	}
	return false, nil
}

func reviewBatchActions(items []runtimeapi.ReviewBatchItem, result runtimeapi.Result) (map[string][]runtimeapi.Action, bool) {
	if result.Text != "" || len(result.Attachments) != 0 || len(result.Actions) > 8 {
		return nil, false
	}
	allowed := make(map[string]bool, len(items))
	for _, item := range items {
		allowed[item.TaskID] = true
	}
	byTask := make(map[string][]runtimeapi.Action)
	for _, action := range result.Actions {
		if !allowed[action.Task] {
			return nil, false
		}
		switch action.Type {
		case "accept_result", "report", "hold_task", "request_approval":
			byTask[action.Task] = append(byTask[action.Task], action)
		default:
			return nil, false
		}
	}
	return byTask, true
}

func savedReviewBatchPair(actions []runtimeapi.Action, project string) (runtimeapi.Result, bool) {
	pair := runtimeapi.Result{Attachments: []runtimeapi.Attachment{}}
	for _, action := range actions {
		if (action.Project != "" && action.Project != project) || len(action.DependsOn) != 0 ||
			action.Model != "" || action.Effort != "" || action.Provider != "" || action.Category != "" ||
			action.ModelReason != "" || action.ReuseWorkspaceJob != "" || action.ReplyTo != "" {
			return runtimeapi.Result{}, false
		}
		action.Task = ""
		pair.Actions = append(pair.Actions, action)
	}
	return pair, len(pair.Actions) == 2 && pair.Actions[0].Type == "accept_result" &&
		pair.Actions[1].Type == "report" && strings.TrimSpace(pair.Actions[1].Body) != ""
}
