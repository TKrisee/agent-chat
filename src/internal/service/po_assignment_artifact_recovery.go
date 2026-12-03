package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// applyAssignmentArtifactRequest records a single request for one blocked row.
// The source must already be visible to this exact PO turn and in a direct
// conversation with its original sender. No locator supplies authority.
func (s *Service) applyAssignmentArtifactRequest(tx *sql.Tx, j job, po agent, a runtimeapi.Action) error {
	if !j.Request.ArtifactRecovery || !j.Request.InitialProjectPlan || po.Role != "po" || po.ID != j.Agent || a.Type != "request_artifact" || a.Project != j.Project || !planKeyPattern.MatchString(a.PlanKey) || !continuationID.MatchString(a.ReplyTo) || strings.TrimSpace(a.Body) == "" || len(a.Body) > 64*1024 || len(a.Title) > 250 || a.Recipient != "" || a.Task != "" || len(a.DependsOn) != 0 || len(a.ReferenceIDs) != 0 || a.ReuseWorkspaceJob != "" || a.ExternalIssueSource != "" || a.ExternalIssueID != "" || a.ExternalIssueRole != "" || a.PlanBlockedReason != "" {
		return workItemPlanning("artifact request requires a specific visible source and blocked work item")
	}
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	var blocked int
	if err := tx.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE task_id=? AND status='active')+(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')`, j.Task, j.Task).Scan(&blocked); err != nil {
		return err
	}
	if blocked != 0 {
		return workItemPlanning("artifact request waits for the parent decision")
	}
	visible := false
	for _, m := range j.Request.Context {
		if m.ID == a.ReplyTo {
			visible = true
			break
		}
	}
	if !visible {
		return workItemPlanning("artifact source is not visible in this task")
	}
	var sender, role, room, sourceTask string
	err := tx.QueryRow(`SELECT sender,role,room_id,COALESCE(task_id,'') FROM messages WHERE id=? AND recipient=? AND (project_id=? OR project_id IS NULL)`, a.ReplyTo, po.ID, j.Project).Scan(&sender, &role, &room, &sourceTask)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("artifact source is not a direct message to this PO")
	}
	if err != nil {
		return err
	}
	if sender == po.ID || room != directRoom(sender, po.ID) || !((sender == operator && role == "operator") || (sender == root && role == "root") || (sender != operator && sender != root && role == "worker")) {
		return workItemPlanning("artifact source sender is unavailable")
	}
	if sender == root && sourceTask != j.Task {
		return workItemPlanning("artifact source belongs to another task")
	}
	if sender != operator && sender != root {
		var n int
		if err = tx.QueryRow(`SELECT count(*) FROM agents w JOIN po_work_items i ON i.child_task_id=? AND i.parent_task_id=? JOIN tasks c ON c.id=i.child_task_id AND c.project_id=w.project_id WHERE w.id=? AND w.project_id=? AND w.role='worker' AND EXISTS(SELECT 1 FROM jobs old JOIN messages input ON input.id=old.source_id JOIN messages output ON output.id=? AND output.sender=w.id AND output.task_id=c.id AND output.seq>input.seq WHERE old.task_id=c.id AND old.agent_id=w.id AND old.kind='work' AND old.status='completed' AND COALESCE(old.diagnostic,'')='') AND NOT EXISTS(SELECT 1 FROM project_team_retired WHERE kind='agent' AND id=w.id)`, sourceTask, j.Task, sender, j.Project, a.ReplyTo).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return workItemPlanning("artifact sender is no longer available")
		}
	}
	var n int
	if err = tx.QueryRow(`SELECT count(*) FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id WHERE r.plan_job_id=? AND r.item_key=? AND r.status='blocked' AND p.parent_task_id=? AND p.project_id=? AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)`, j.ID, a.PlanKey, j.Task, j.Project).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return workItemPlanning("artifact request does not identify a blocked plan item")
	}
	var revision string
	err = tx.QueryRow(`SELECT r.revision FROM project_goal_revisions r JOIN project_goals g ON g.project_id=r.project_id AND g.status='active' WHERE r.project_id=?`, j.Project).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("artifact request needs a current active goal")
	}
	if err != nil {
		return err
	}
	id := newID()
	text := a.Body
	if title := strings.TrimSpace(a.Title); title != "" {
		text = title + "\n\n" + text
	}
	if err = addMessage(tx, id, po.ID, sender, "po", text, j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, id, a.ReplyTo); err != nil {
		return err
	}
	var child any
	var waitReason string
	if role == "root" {
		waitReason = "The original sender is Root; an exact threaded replacement route is not available."
	}
	if role == "worker" {
		childID := newID()
		brief := "For this already-authorized item, provide the requested existing evidence, if available. If it cannot be supplied safely, report the exact missing input. Recreate it only if the required inputs and authority are verified. Do not replay previous work or widen scope. Request: " + a.Body
		if _, err = tx.Exec(`SAVEPOINT artifact_sender`); err != nil {
			return err
		}
		err = s.queuePOWorkItem(tx, j, po, runtimeapi.Action{Type: "queue_work_item", Project: j.Project, Recipient: sender, Title: "Provide requested evidence", Body: brief}, plannedWorkItem{child: childID})
		if err != nil {
			var planning *workItemPlanningError
			if !errors.As(err, &planning) {
				return err
			}
			if _, rollbackErr := tx.Exec(`ROLLBACK TO artifact_sender`); rollbackErr != nil {
				return rollbackErr
			}
			waitReason = planning.Error()
		} else {
			child = childID
		}
		if _, err = tx.Exec(`RELEASE artifact_sender`); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT INTO po_artifact_requests(plan_job_id,item_key,project_id,parent_task_id,po_id,original_message_id,original_sender,goal_revision,request_message_id,sender_child_task_id,sender_wait_reason) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, j.ID, a.PlanKey, j.Project, j.Task, po.ID, a.ReplyTo, sender, revision, id, child, waitReason)
	if err != nil {
		return fmt.Errorf("artifact request: %w", err)
	}
	if waitReason != "" {
		_, err = tx.Exec(`UPDATE po_assignment_plan_rows SET reason=? WHERE plan_job_id=? AND item_key=? AND status='blocked'`, waitReason, j.ID, a.PlanKey)
		if err != nil {
			return err
		}
	}
	return nil
}

// recordArtifactReplacement only records an exact same-sender threaded reply
// with a newly attached managed object. Its caller owns the scoped PO wake.
func (s *Service) recordArtifactReplacement(tx *sql.Tx, messageID string) (bool, error) {
	var request, plan, key, project, parent, po, sender, revision, attachment string
	err := tx.QueryRow(`SELECT r.request_message_id,r.plan_job_id,r.item_key,r.project_id,r.parent_task_id,r.po_id,r.original_sender,r.goal_revision,(SELECT id FROM attachments WHERE message_id=answer.id) FROM po_artifact_requests r JOIN message_replies link ON link.parent_id=r.request_message_id JOIN messages answer ON answer.id=link.message_id JOIN messages request ON request.id=r.request_message_id JOIN messages original ON original.id=r.original_message_id WHERE answer.id=? AND original.role<>'root' AND r.replacement_message_id IS NULL AND answer.sender=r.original_sender AND answer.role=original.role AND answer.recipient=r.po_id AND answer.room_id=request.room_id AND answer.seq>request.seq AND (SELECT count(*) FROM attachments a WHERE a.message_id=answer.id)=1 AND EXISTS(SELECT 1 FROM attachments a WHERE a.message_id=answer.id AND length(a.content)<=?)`, messageID, maxAttachment).Scan(&request, &plan, &key, &project, &parent, &po, &sender, &revision, &attachment)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM projects p JOIN tasks t ON t.id=? AND t.project_id=p.id JOIN po_assignment_plan_rows r ON r.plan_job_id=? AND r.item_key=? JOIN project_goal_revisions gr ON gr.project_id=p.id AND gr.revision=? JOIN project_goals g ON g.project_id=p.id AND g.status='active' WHERE p.id=? AND p.po_id=? AND p.stopped=0 AND t.owner_id=? AND t.status='assigned' AND r.status='blocked' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256) AND NOT EXISTS(SELECT 1 FROM project_team_retired WHERE (kind='agent' AND id=?) OR (kind='task' AND id=?)) AND NOT EXISTS(SELECT 1 FROM task_holds WHERE task_id=? AND status='active') AND NOT EXISTS(SELECT 1 FROM approvals WHERE task_id=? AND status='pending')`, parent, plan, key, revision, project, po, po, po, parent, parent, parent).Scan(&n)
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, nil
	}
	if sender != operator && sender != root {
		if err = tx.QueryRow(`SELECT count(*) FROM agents WHERE id=? AND project_id=? AND role='worker' AND NOT EXISTS(SELECT 1 FROM project_team_retired WHERE kind='agent' AND id=?)`, sender, project, sender).Scan(&n); err != nil {
			return false, err
		}
		if n != 1 {
			return false, nil
		}
	}
	result, err := tx.Exec(`UPDATE po_artifact_requests SET replacement_message_id=?,replacement_attachment_id=? WHERE request_message_id=? AND replacement_message_id IS NULL`, messageID, attachment, request)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// recordWorkerArtifactReplacement only links the receipt of the exact
// explicitly queued evidence task. The normal PO review remains mandatory.
func (s *Service) recordWorkerArtifactReplacement(tx *sql.Tx, j job, messageID string) (bool, error) {
	if j.Kind != "work" || j.Task == "" {
		return false, nil
	}
	var request string
	err := tx.QueryRow(`SELECT request_message_id FROM po_artifact_requests WHERE sender_child_task_id=? AND project_id=? AND original_sender=? AND replacement_message_id IS NULL`, j.Task, j.Project, j.Agent).Scan(&request)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, messageID, request); err != nil {
		return false, err
	}
	return s.recordArtifactReplacement(tx, messageID)
}
