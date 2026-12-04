package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// prepareReviewBatch selects only already-pending ordinary reviews for the
// same PO/project. Their original jobs remain pending and are fenced by the
// durable membership table until this leader has a known outcome.
func (s *Service) prepareReviewBatch(tx *sql.Tx, first rawJob) (rawJob, error) {
	if first.Kind != "review" || first.Status != "pending" || first.Request.Role != "po" {
		return first, nil
	}
	var markerProject, markerAgent, markerPath string
	markerErr := tx.QueryRow(`SELECT project_id,agent_id,path FROM persistent_workspace_jobs WHERE job_id=?`, first.ID).Scan(&markerProject, &markerAgent, &markerPath)
	if markerErr != nil && !errors.Is(markerErr, sql.ErrNoRows) {
		return first, markerErr
	}
	if markerErr == nil && (markerProject != first.Project || markerAgent != first.Agent || markerPath != first.Request.Workspace) {
		return first, nil
	}
	if errors.Is(markerErr, sql.ErrNoRows) && s.isNewWorkspacePath(first.job, "workspaces", first.Agent) {
		return first, nil
	}
	var excluded int
	if err := tx.QueryRow(`SELECT count(*) FROM po_review_batch_exclusions WHERE member_id=?`, first.ID).Scan(&excluded); err != nil {
		return first, err
	}
	if excluded != 0 {
		return first, nil
	}
	rows, err := querySlice(tx, `SELECT `+jobColumns+` FROM jobs j WHERE j.agent_id=? AND j.project_id=? AND j.kind='review' AND j.status='pending' AND j.next_at<=? AND EXISTS(SELECT 1 FROM po_work_items a JOIN po_work_items b ON b.parent_task_id=a.parent_task_id WHERE a.child_task_id=? AND b.child_task_id=j.task_id) AND NOT EXISTS(SELECT 1 FROM po_review_batch_members b WHERE b.member_id=j.id) AND NOT EXISTS(SELECT 1 FROM po_review_batch_exclusions b WHERE b.member_id=j.id) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id) ORDER BY j.next_at,j.rowid LIMIT 4`, func(rows *sql.Rows) (rawJob, error) { return scanJob(rows) }, first.Agent, first.Project, now(), first.Task)
	if err != nil {
		return first, err
	}
	if len(rows) < 2 {
		return first, nil
	}
	totalRequestBytes := 0
	for i := range rows {
		m := &rows[i]
		totalRequestBytes += len(m.request)
		// The native prompt is passed as an argument. Avoid combining large
		// requests into an avoidable prelaunch OS argument-limit failure.
		if totalRequestBytes > 96*1024 {
			return first, nil
		}
		if err = json.Unmarshal(m.request, &m.Request); err != nil {
			return first, err
		}
		if m.Request.Role != "po" || m.Request.Kind != "review" || m.Request.ID != m.ID || m.Request.AgentID != m.Agent || m.Request.ProjectID != m.Project || m.Request.TaskID != m.Task {
			return first, nil
		}
		if m.Request.ChildReceiptOnly || m.Request.ChildHoldReview || m.Request.ReportOnly || m.Request.ParentHoldProgressReview || m.Request.ParentPlanning {
			return first, nil
		}
		var recovery int
		if err = tx.QueryRow(`SELECT count(*) FROM workspace_receipt_recoveries WHERE review_job_id=?`, m.ID).Scan(&recovery); err != nil {
			return first, err
		}
		if recovery != 0 {
			return first, nil
		}
		if m.Request.Model != first.Request.Model || m.Request.Effort != first.Request.Effort || m.Request.Workspace != first.Request.Workspace || m.Request.Provider != first.Request.Provider || m.Request.ProviderID != first.Request.ProviderID || m.Request.ProviderPort != first.Request.ProviderPort || m.Request.ModelSelection != first.Request.ModelSelection {
			return first, nil
		}
		pinned := false
		for _, message := range m.Request.Context {
			if message.ID == m.Source && message.Role == "worker" {
				pinned = true
			}
		}
		if !pinned {
			return first, nil
		}
		// File-bearing reviews retain the existing singleton path, which can
		// forward exact receipt attachments to an approval or report.
		for _, message := range m.Request.Context {
			if len(message.Attachments) != 0 {
				return first, nil
			}
		}
		var receiptFiles int
		if err = tx.QueryRow(`SELECT count(*) FROM message_attachments WHERE message_id=?`, m.Source).Scan(&receiptFiles); err != nil {
			return first, err
		}
		if receiptFiles != 0 {
			return first, nil
		}
		if _, err = activeReviewWorker(tx, m.job, m.Agent); err != nil {
			if errors.Is(err, errWorkflow) {
				return first, nil
			}
			return first, err
		}
		po, err := getAgent(tx, m.Agent)
		if err != nil {
			return first, err
		}
		private, err := poHasPrivateOperatorInput(tx, m.job, po)
		if err != nil {
			return first, err
		}
		if private {
			return first, nil
		}
		var eligible int
		if err = tx.QueryRow(`SELECT count(*) FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=? AND p.stopped=0 JOIN messages receipt ON receipt.id=? AND receipt.task_id=t.id AND receipt.project_id=p.id AND receipt.recipient=p.po_id AND receipt.role='worker' WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='review' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id IN (p.po_id,receipt.sender))) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (t.id,(SELECT parent_task_id FROM po_work_items WHERE child_task_id=t.id)) AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (t.id,(SELECT parent_task_id FROM po_work_items WHERE child_task_id=t.id)) AND a.status='pending')`, m.Agent, m.Source, m.Task, m.Project, m.Agent).Scan(&eligible); err != nil {
			return first, err
		}
		if eligible != 1 {
			return first, nil
		}
		if err = s.attachmentAliases(tx, &m.job); err != nil {
			return first, err
		}
		m.request, err = json.Marshal(m.Request)
		if err != nil {
			return first, err
		}
		if _, err = tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND status='pending'`, m.request, m.ID); err != nil {
			return first, err
		}
		if _, err = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, m.ID); err != nil {
			return first, err
		}
	}
	leader := first
	leader.ID = newID()
	leader.Source = newID()
	leader.Kind = "po_review_batch"
	leader.Request = first.Request
	leader.Request.TechnicalHoldSelection = false
	leader.Request.AllowTechnicalHoldResolution = false
	leader.Request.ID = leader.ID
	leader.Request.Kind = leader.Kind
	leader.Request.Context = nil
	leader.Request.ReviewBatch = nil
	leader.Request.Instructions = "Review each independent task-scoped receipt. For each child return either exactly one accept_result followed by one report, one hold_task for a real prerequisite with a specific reason, or one request_approval for a genuine operator decision. Every action must carry that child's exact task ID. For a hold leave recipient empty. Do not combine facts between children, infer approval, or accept an incomplete review. Return an empty text field and no attachments. Existing holds, stops and authority remain in force."
	for _, m := range rows {
		leader.Request.ReviewBatch = append(leader.Request.ReviewBatch, runtimeapi.ReviewBatchItem{JobID: m.ID, TaskID: m.Task, ReceiptID: m.Source, Instructions: m.Request.Instructions, Context: m.Request.Context})
		leader.Request.Context = append(leader.Request.Context, runtimeapi.Message{ID: m.Task, Role: "system", Text: fmt.Sprintf("BEGIN child task %s; original review %s; receipt %s. Original task instructions follow as scope context; use the batch output rules instead of their single-task output formatting:\n%s", m.Task, m.ID, m.Source, m.Request.Instructions)})
		leader.Request.Context = append(leader.Request.Context, m.Request.Context...)
		leader.Request.Context = append(leader.Request.Context, runtimeapi.Message{Role: "system", Text: "END child task " + m.Task})
	}
	if err = addMessage(tx, leader.Source, "service", leader.Agent, "system", "Review a bounded batch of independently pinned worker receipts.", leader.Project, leader.Task); err != nil {
		return first, err
	}
	leader.request, err = json.Marshal(leader.Request)
	if err != nil {
		return first, err
	}
	if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,?,'pending',?,?)`, leader.ID, leader.Agent, leader.Project, leader.Task, leader.Source, leader.Kind, leader.request, now()); err != nil {
		return first, err
	}
	// The synthetic leader uses the first member's exact PO workspace. Carry
	// its durable custody binding, rather than turning that path into an
	// unbound legacy request. Legacy/external members have no such marker.
	if markerErr == nil {
		if _, err = tx.Exec(`INSERT INTO persistent_workspace_jobs(job_id,project_id,agent_id,path) VALUES(?,?,?,?)`, leader.ID, markerProject, markerAgent, markerPath); err != nil {
			return first, err
		}
	}
	for _, m := range rows {
		if _, err = tx.Exec(`INSERT INTO po_review_batch_members(leader_id,member_id) VALUES(?,?)`, leader.ID, m.ID); err != nil {
			return first, err
		}
		if _, err = tx.Exec(`INSERT INTO po_review_batch_history(leader_id,member_id) VALUES(?,?)`, leader.ID, m.ID); err != nil {
			return first, err
		}
	}
	return leader, nil
}

// finishReviewBatch applies only complete, task-keyed accept/report pairs.
// Omitted or rejected members stay fenced: a PO turn can have tool effects,
// so lack of an app action is not proof that a rerun would be safe.
func (s *Service) finishReviewBatch(j job, result runtimeapi.Result) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.write(func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRow(`SELECT status FROM jobs WHERE id=?`, j.ID).Scan(&state); err != nil {
			return err
		}
		if state == "completed" {
			return nil
		}
		if state != "submitted" && state != "running" {
			return errConflict
		}
		byTask, validShape := reviewBatchActions(j.Request.ReviewBatch, result)
		po, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		private, err := reviewBatchHasPrivateOperatorInput(tx, j.Request, po)
		if err != nil {
			return err
		}
		if private {
			validShape = false
		}
		for _, item := range j.Request.ReviewBatch {
			var member rawJob
			var err error
			member, err = scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j JOIN po_review_batch_members b ON b.member_id=j.id WHERE b.leader_id=? AND b.member_id=? AND j.status='pending'`, j.ID, item.JobID))
			if err != nil {
				return err
			}
			if err = json.Unmarshal(member.request, &member.Request); err != nil {
				return err
			}
			actions := byTask[item.TaskID]
			pair := len(actions) == 2 && actions[0].Type == "accept_result" && actions[1].Type == "report"
			hold := len(actions) == 1 && actions[0].Type == "hold_task" && actions[0].Recipient == "" && strings.TrimSpace(actions[0].Body) != ""
			approval := len(actions) == 1 && actions[0].Type == "request_approval" && strings.TrimSpace(actions[0].Body) != ""
			if !validShape || member.Task != item.TaskID || member.Source != item.ReceiptID || member.Agent != j.Agent || member.Project != j.Project || (!pair && !hold && !approval) {
				continue
			}
			var eligible int
			if err = tx.QueryRow(`SELECT count(*) FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=? AND p.stopped=0 JOIN messages receipt ON receipt.id=? AND receipt.task_id=t.id AND receipt.project_id=p.id AND receipt.recipient=p.po_id AND receipt.role='worker' WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='review' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id IN (p.po_id,receipt.sender))) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (t.id,(SELECT parent_task_id FROM po_work_items WHERE child_task_id=t.id)) AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (t.id,(SELECT parent_task_id FROM po_work_items WHERE child_task_id=t.id)) AND a.status='pending')`, member.Agent, member.Source, member.Task, member.Project, member.Agent).Scan(&eligible); err != nil {
				return err
			}
			if eligible != 1 {
				continue
			}
			for i := range actions {
				actions[i].Task = ""
			}
			if _, err = tx.Exec(`SAVEPOINT batch_child`); err != nil {
				return err
			}
			childResult := runtimeapi.Result{Actions: actions, Attachments: []runtimeapi.Attachment{}}
			err = s.applyResult(tx, member.job, childResult, nil)
			if err != nil {
				if !errors.Is(err, errWorkflow) {
					return err
				}
				if _, err = tx.Exec(`ROLLBACK TO batch_child`); err != nil {
					return err
				}
				if _, err = tx.Exec(`RELEASE batch_child`); err != nil {
					return err
				}
				continue
			}
			payload, err := json.Marshal(childResult)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=NULL WHERE id=? AND status='pending'`, payload, member.ID); err != nil {
				return err
			}
			if err = s.maybeEnqueueAcceptedFeedback(tx, member.job, actions); err != nil {
				return err
			}
			if _, err = tx.Exec(`DELETE FROM po_review_batch_members WHERE leader_id=? AND member_id=?`, j.ID, member.ID); err != nil {
				return err
			}
			if _, err = tx.Exec(`RELEASE batch_child`); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE jobs SET status='completed',result=? WHERE id=?`, payload, j.ID); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE jobs SET diagnostic='Batched review needs reconciliation; ask Root before retrying.' WHERE id IN (SELECT member_id FROM po_review_batch_members WHERE leader_id=?) AND status='pending'`, j.ID)
		if err != nil {
			return err
		}
		if err = s.recordFencedBatchOutcomes(tx, j.ID); err != nil {
			return err
		}
		return s.reconcileProjectWakes(tx, j.Project)
	})
	if err == nil {
		s.cancelStoppedRuns()
		s.signal()
	}
	return err
}

func (s *Service) recordFencedBatchOutcomes(tx *sql.Tx, leader string) error {
	items, err := querySlice(tx, `SELECT j.id,j.task_id,j.project_id FROM po_review_batch_members b JOIN jobs j ON j.id=b.member_id WHERE b.leader_id=? AND j.status='pending'`, func(rows *sql.Rows) (job, error) {
		var j job
		err := rows.Scan(&j.ID, &j.Task, &j.Project)
		return j, err
	}, leader)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	// One batch is restricted to one parent. Keep member job IDs available for
	// their eventual independently recovered completion events.
	j := items[0]
	j.ID = leader
	if err = s.maybeFollowParent(tx, j); err != nil {
		return err
	}
	return nil
}

// The runner's durable prelaunch proof is the only automatic release path.
func (s *Service) releaseUnstartedReviewBatch(j job, reason error) error {
	return s.write(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status IN ('submitted','running')`, reason.Error(), j.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errConflict
		}
		if _, err = tx.Exec(`INSERT INTO po_review_batch_exclusions(member_id) SELECT member_id FROM po_review_batch_members WHERE leader_id=? ON CONFLICT DO NOTHING`, j.ID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM po_review_batch_members WHERE leader_id=?`, j.ID)
		return err
	})
}
