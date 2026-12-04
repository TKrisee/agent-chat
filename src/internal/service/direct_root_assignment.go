package service

import (
	"database/sql"
	"errors"
	"fmt"
)

// A missing goal is recorded explicitly; an operator's clear new brief does
// not require manufacturing a goal. Any later goal change invalidates it.
func directGoalState(tx *sql.Tx, project string) (string, string, error) {
	var status, revision string
	err := tx.QueryRow(`SELECT g.status,COALESCE(r.revision,'') FROM project_goals g LEFT JOIN project_goal_revisions r ON r.project_id=g.project_id WHERE g.project_id=?`, project).Scan(&status, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if revision == "" {
		if _, err = tx.Exec(`INSERT INTO project_goal_revisions(project_id,revision) VALUES(?,?) ON CONFLICT(project_id) DO NOTHING`, project, newID()); err != nil {
			return "", "", err
		}
		if err = tx.QueryRow(`SELECT revision FROM project_goal_revisions WHERE project_id=?`, project).Scan(&revision); err != nil {
			return "", "", err
		}
	}
	return status, revision, nil
}

func directRootAssignmentValid(tx *sql.Tx, j job) (bool, bool, error) {
	return directRootAssignmentValidAtStatus(tx, j, "assigned")
}

// A blocked status is requested only after a receipt-specific fence check.
// The ordinary direct assignment and child dispatch paths require assigned.
func directRootAssignmentValidAtStatus(tx *sql.Tx, j job, taskStatus string) (bool, bool, error) {
	if taskStatus == "assigned" {
		if bound, current, err := validSupplementalReoffer(tx, j); bound || err != nil {
			return bound, current, err
		}
	}

	return directRootAuthority(tx, j, taskStatus, "")
}

func directRootAuthority(tx *sql.Tx, j job, taskStatus, work string) (bool, bool, error) {
	var status, revision, origin, assignment, project, po string
	err := tx.QueryRow(`SELECT goal_status,goal_revision,origin_id,assignment_id,project_id,po_id FROM direct_root_assignments WHERE task_id=?`, j.Task).Scan(&status, &revision, &origin, &assignment, &project, &po)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if j.Project != project || j.Agent != po || j.Kind != "assignment" || j.Source != assignment || j.Request.ID != j.ID || j.Request.Kind != j.Kind || j.Request.Role != "po" || j.Request.TaskID != j.Task || j.Request.ProjectID != j.Project || j.Request.AgentID != j.Agent {
		return true, false, nil
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM direct_root_assignments d JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0 JOIN agents po ON po.id=p.po_id AND po.role='po' AND po.project_id=p.id JOIN tasks t ON t.id=d.task_id AND t.project_id=p.id AND t.owner_id=p.po_id AND t.status=? JOIN task_origins o ON o.task_id=t.id AND o.message_id=d.origin_id JOIN messages original ON original.id=d.origin_id AND original.sender='operator' AND original.recipient='root' AND original.role='operator' JOIN messages m ON m.id=d.assignment_id AND m.sender='root' AND m.recipient=po.id AND m.role='root' AND m.project_id=p.id AND m.task_id=t.id WHERE d.task_id=? AND d.origin_id=? AND d.assignment_id=? AND COALESCE((SELECT g.status FROM project_goals g WHERE g.project_id=p.id),'')=? AND COALESCE((SELECT rev.revision FROM project_goal_revisions rev WHERE rev.project_id=p.id),'')=? AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT `+directAuthorityApproval+` AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=po.id) OR (r.kind='job' AND r.id=d.root_job_id))`, taskStatus, j.Task, origin, assignment, status, revision, work, work).Scan(&n)
	return true, n == 1, err
}

// Only children created by the original direct PO assignment inherit its
// authority fence; later ordinary task families retain their existing gates.
func directRootChildValid(tx *sql.Tx, j job) (bool, bool, error) {
	var parent, po, project, source string
	err := tx.QueryRow(`SELECT d.task_id,d.po_id,d.project_id,d.assignment_id FROM direct_root_children c JOIN direct_root_assignments d ON d.task_id=c.parent_task_id WHERE c.job_id=?`, j.ID).Scan(&parent, &po, &project, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	var assignmentJob job
	assignmentJob.Kind, assignmentJob.Task, assignmentJob.Project, assignmentJob.Agent, assignmentJob.Source = "assignment", parent, project, po, source
	err = tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment' AND source_id=?`, parent, source).Scan(&assignmentJob.ID)
	if err != nil {
		return true, false, err
	}
	assignmentJob.Request.ID, assignmentJob.Request.Kind, assignmentJob.Request.Role = assignmentJob.ID, "assignment", "po"
	assignmentJob.Request.TaskID, assignmentJob.Request.ProjectID, assignmentJob.Request.AgentID = parent, project, po
	_, ok, err := directRootAuthority(tx, assignmentJob, "assigned", j.ID)
	if err != nil || !ok || j.Project != project || j.Kind != "work" {
		return true, false, err
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM direct_root_children c JOIN jobs w ON w.id=c.job_id JOIN tasks t ON t.id=c.child_task_id AND t.id=w.task_id AND t.project_id=w.project_id AND t.owner_id=w.agent_id AND t.status='queued' JOIN messages m ON m.id=w.source_id AND m.task_id=t.id AND m.project_id=t.project_id AND m.sender=? AND m.recipient=w.agent_id AND m.role='po' WHERE c.job_id=? AND NOT `+directChildLocalGate+` AND w.id=? AND w.task_id=? AND w.project_id=? AND w.agent_id=? AND w.source_id=? AND w.kind='work'`, po, j.ID, j.ID, j.Task, j.Project, j.Agent, j.Source).Scan(&n)
	return true, n == 1, err
}

func recordDirectRootAssignment(tx *sql.Tx, j job, project, task, po, assignment string) error {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM jobs j JOIN messages m ON m.id=? AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id=? WHERE j.id=? AND j.agent_id='root' AND j.status IN ('submitted','running','completed') AND ((j.kind IN ('operator_message','approval_approved') AND j.source_id=m.id) OR j.kind IN ('root_backlog','root_independent_backlog','task_blocked'))`, j.Source, directRoom(operator, "root"), j.ID).Scan(&n)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: operator authority unavailable", errWorkflow)
	}
	status, rev, err := directGoalState(tx, project)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,?,?,?,?,?,?,?)`, task, project, po, j.ID, j.Source, assignment, status, rev)
	return err
}
