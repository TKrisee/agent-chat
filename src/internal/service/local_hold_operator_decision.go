package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// Only explicitly Root-addressed PO progress already in this turn can be
// cited. The cited text is provenance, never copied to the operator.
func offerLocalHoldDecisionRefs(tx *sql.Tx, req *runtimeapi.Request) error {
	for _, m := range req.Context {
		if !continuationID.MatchString(m.ID) || m.Role != "po" || m.Sender == "" || m.GroupRecipient != "" || strings.TrimSpace(m.Text) == "" {
			continue
		}
		var valid bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m JOIN po_explicit_progress p ON p.message_id=m.id JOIN projects project ON project.id=m.project_id AND project.po_id=m.sender WHERE m.id=? AND m.project_id=? AND m.task_id=? AND m.sender=project.po_id AND m.recipient='root' AND m.role='po' AND m.room_id=? AND m.seq>COALESCE((SELECT max(note.seq) FROM task_holds old JOIN po_followups f ON f.trigger_id=old.job_id JOIN messages note ON note.id=f.source_id WHERE old.task_id=m.task_id AND old.status='resolved'),0))`, m.ID, req.ProjectID, req.TaskID, directRoomForPO(m.Sender)).Scan(&valid)
		if err != nil {
			return err
		}
		if valid && !slices.Contains(req.LocalHoldDecisionRefs, m.ID) {
			req.LocalHoldDecisionRefs = append(req.LocalHoldDecisionRefs, m.ID)
		}
	}
	return nil
}

func directRoomForPO(po string) string { return directRoom(po, root) }

func (s *Service) requestLocalHoldOperatorDecision(tx *sql.Tx, j job, a runtimeapi.Action) error {
	if j.Agent != root || j.Kind != "task_blocked" || !j.Request.LocalHoldSupervisor || a.Type != "request_approval" || a.Project != j.Project || (a.Recipient != "" && a.Recipient != operator) || a.Task != "" || len(a.DependsOn) != 0 || strings.TrimSpace(a.Title) == "" || len(a.Title) > 250 || strings.TrimSpace(a.Body) == "" || len(a.Body) > 4096 || !slices.Contains(j.Request.LocalHoldDecisionRefs, a.ReplyTo) {
		return fmt.Errorf("%w: invalid local hold decision request", errWorkflow)
	}
	visible := false
	for _, m := range j.Request.Context {
		if m.ID == a.ReplyTo {
			visible = true
			break
		}
	}
	if !visible {
		return fmt.Errorf("%w: decision source is not visible", errWorkflow)
	}
	h, ok, err := s.activeTaskHold(tx, j.Task)
	if err != nil {
		return err
	}
	if !ok || h.legacy || h.project != j.Project || h.rootSource != j.Source {
		return fmt.Errorf("%w: local hold unavailable", errWorkflow)
	}
	allowed, err := s.holdCanResolveExcluding(tx, h, j.ID, false)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("%w: local hold is not current", errWorkflow)
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM task_local_supervisions x JOIN task_local_holds l ON l.job_id=x.hold_job_id JOIN task_holds h ON h.job_id=l.job_id JOIN tasks t ON t.id=h.task_id JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0 JOIN agents po ON po.id=h.po_id AND po.project_id=p.id AND po.role='po' JOIN direct_root_assignments d ON d.task_id=COALESCE((SELECT parent_task_id FROM po_work_items WHERE child_task_id=t.id),t.id) AND d.project_id=p.id AND d.po_id=po.id AND d.assignment_id=h.assignment_id JOIN task_origins o ON o.task_id=d.task_id AND o.message_id=d.origin_id JOIN messages m ON m.id=? AND m.project_id=p.id AND m.task_id=t.id AND m.sender=po.id AND m.recipient='root' AND m.role='po' AND m.room_id=? JOIN po_explicit_progress progress ON progress.message_id=m.id WHERE x.source_id=? AND x.recovery_task_id IS NULL AND h.job_id=? AND h.status='active' AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=d.goal_status AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=d.goal_revision AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (t.id,d.task_id)) OR (r.kind='agent' AND r.id=po.id) OR (r.kind='job' AND r.id IN (h.job_id,d.root_job_id))) AND NOT EXISTS(SELECT 1 FROM local_hold_operator_approvals used WHERE used.hold_job_id=h.job_id)`, a.ReplyTo, directRoomForPO(h.po), j.Source, h.job).Scan(&n)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: local hold decision source unavailable", errWorkflow)
	}
	var recent bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.seq>COALESCE((SELECT max(note.seq) FROM task_holds old JOIN po_followups f ON f.trigger_id=old.job_id JOIN messages note ON note.id=f.source_id WHERE old.task_id=m.task_id AND old.status='resolved'),0))`, a.ReplyTo).Scan(&recent); err != nil {
		return err
	}
	if !recent {
		return fmt.Errorf("%w: local hold decision source predates a resolved hold", errWorkflow)
	}
	return recordLocalHoldApproval(tx, j, h.job, a)
}

func recordLocalHoldApproval(tx *sql.Tx, j job, hold string, a runtimeapi.Action) error {
	id := newID()
	if _, err := tx.Exec(`INSERT INTO approvals VALUES(?,?,?,?,?,?,'pending')`, id, j.Project, j.Task, root, a.Title, a.Body); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO local_hold_operator_approvals(approval_id,hold_job_id,progress_id) VALUES(?,?,?)`, id, hold, a.ReplyTo); err != nil {
		return err
	}
	messageID := newID()
	if err := addMessage(tx, messageID, root, operator, "root", fmt.Sprintf("Root requests your decision: %s\n\n%s", a.Title, a.Body), j.Project, j.Task); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO approval_deliveries(approval_id,message_id) VALUES(?,?)`, id, messageID)
	return err
}

// Record a decision without treating it as permission to resume the hold or
// launching an unrestricted approval turn.
func (s *Service) recordLocalHoldOperatorDecision(tx *sql.Tx, id, decision, note string) (bool, error) {
	var project, task, title, body string
	err := tx.QueryRow(`SELECT COALESCE(a.project_id,''),COALESCE(a.task_id,''),a.title,a.body FROM local_hold_operator_approvals x JOIN approvals a ON a.id=x.approval_id WHERE x.approval_id=?`, id).Scan(&project, &task, &title, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	text := "Operator " + decision + " “" + title + "”.\n" + body
	if note != "" {
		text += "\n\nOperator decision note: " + note
	}
	if err = addMessage(tx, newID(), operator, root, "operator", text, project, task); err != nil {
		return true, err
	}
	var po string
	err = tx.QueryRow(`SELECT h.po_id FROM local_hold_operator_approvals x JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active' JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id JOIN tasks t ON t.id=h.task_id AND t.project_id=p.id AND t.owner_id=h.po_id AND t.status='blocked' WHERE x.approval_id=?`, id).Scan(&po)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	source := newID()
	text = "Informational operator decision; this does not release the hold or grant authority.\n\n" + text
	if err = addMessage(tx, source, "service", po, "system", text, project, task); err != nil {
		return true, err
	}
	return true, s.enqueueLocalHoldAnswerAssessment(tx, id, source, po, project, task, text)
}
