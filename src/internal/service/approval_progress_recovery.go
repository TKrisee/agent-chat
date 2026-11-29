package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"errors"
)

func approvedDecisionForJob(tx *sql.Tx, jobID, task, project, po string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id JOIN approvals ap ON ap.task_id=j.task_id AND ap.project_id=j.project_id AND ap.requested_by=j.agent_id AND ap.status='approved' LEFT JOIN approval_decision_notes note ON note.approval_id=ap.id WHERE j.id=? AND j.kind='approval_approved' AND j.task_id=? AND j.project_id=? AND j.agent_id=? AND m.sender='operator' AND m.recipient=? AND m.role='operator' AND m.room_id=? AND m.task_id=j.task_id AND m.project_id=j.project_id AND m.text=('Operator approved “'||ap.title||'”.'||char(10)||ap.body||CASE WHEN COALESCE(note.note,'')<>'' THEN char(10)||char(10)||'Operator decision note: '||note.note ELSE '' END)`, jobID, task, project, po, po, directRoom(operator, po)).Scan(&n)
	return n == 1, err
}

func (s *Service) approvedProgressRecovery(tx *sql.Tx, task string) (out approvalPlanningRecovery, ok bool, err error) {
	var stopped int
	err = tx.QueryRow(`SELECT p.id,p.po_id,p.stopped FROM tasks t JOIN projects p ON p.id=t.project_id JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po' WHERE t.id=? AND t.status='blocked' AND t.owner_id=p.po_id`, task).Scan(&out.project, &out.po, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil || stopped != 0 {
		return out, false, err
	}
	var kind, status, diagnostic, agent string
	var payload []byte
	err = tx.QueryRow(`SELECT id,source_id,kind,status,COALESCE(diagnostic,''),agent_id,result FROM jobs WHERE task_id=? ORDER BY rowid DESC LIMIT 1`, task).Scan(&out.failed, &out.decision, &kind, &status, &diagnostic, &agent, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if kind != "approval_approved" || status != "completed" || agent != out.po || diagnostic != "invalid runtime result: progress note outside PO task scope" {
		return out, false, nil
	}
	inspector, yes := s.runtimeSetup().(runtimeapi.LegacyApprovedProgressInspector)
	if !yes {
		return out, false, nil
	}
	target, workspace, proof := inspector.LegacyApprovedProgress(context.Background(), payload, out.project)
	if !proof {
		return out, false, nil
	}
	out.workspaceJob = workspace
	ok, err = approvedDecisionForJob(tx, out.failed, task, out.project, out.po)
	if err != nil || !ok {
		return out, false, err
	}
	out.assignment, err = s.poAssignmentSource(tx, job{ID: out.failed, Task: task, Project: out.project}, out.po)
	if errors.Is(err, errWorkflow) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	var workers int
	err = tx.QueryRow(`SELECT count(*),COALESCE(min(id),'') FROM agents WHERE project_id=? AND role='worker' AND (id=? OR name=?)`, out.project, target, target).Scan(&workers, &out.worker)
	if err != nil || workers != 1 {
		return out, false, err
	}
	proven, e := workspaceSourceProven(tx, workspace)
	if e != nil {
		return out, false, e
	}
	if !proven {
		return out, false, nil
	}
	var sourceConflicts int
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE task_id=old.task_id AND status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM task_holds WHERE task_id=old.task_id AND status='active')+(SELECT count(*) FROM approvals WHERE task_id=old.task_id AND status='pending') FROM jobs old WHERE old.id=?`, workspace).Scan(&sourceConflicts)
	if err != nil {
		return out, false, err
	}
	if sourceConflicts != 0 {
		return out, false, nil
	}
	err = tx.QueryRow(`SELECT count(*) FROM project_workspace_jobs w JOIN workspace_reuse_leases l ON l.path=w.path JOIN jobs j ON j.id=l.job_id AND j.status IN ('pending','submitted','running','uncertain') WHERE w.job_id=?`, workspace).Scan(&sourceConflicts)
	if err != nil {
		return out, false, err
	}
	if sourceConflicts != 0 {
		return out, false, nil
	}
	var conflicts int
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM task_holds WHERE task_id=? AND status='active')+(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')+(SELECT count(*) FROM po_followups WHERE trigger_id=?)+(SELECT count(*) FROM jobs WHERE agent_id=? AND kind='work' AND status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM workspace_reuse_leases l JOIN jobs x ON x.id=l.job_id WHERE l.source_job_id=? AND x.status IN ('pending','submitted','running','uncertain'))+(SELECT CASE WHEN EXISTS(SELECT 1 FROM jobs old JOIN po_work_items i ON i.child_task_id=old.task_id JOIN project_workspace_jobs w ON w.job_id=old.id AND w.created=1 WHERE old.id=? AND old.agent_id=? AND old.project_id=? AND i.parent_task_id=?) THEN 0 ELSE 1 END)`, task, task, task, out.failed, out.worker, workspace, workspace, out.worker, out.project, task).Scan(&conflicts)
	return out, err == nil && conflicts == 0, err
}
