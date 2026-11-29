package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"errors"
)

func (s *Service) parentHoldProgressRecovery(tx *sql.Tx, task string) (out parentAmbiguityRecovery, ok bool, err error) {
	var stopped int
	err = tx.QueryRow(`SELECT p.id,p.po_id,p.stopped FROM tasks t JOIN projects p ON p.id=t.project_id JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po' WHERE t.id=? AND t.status='blocked' AND t.owner_id=p.po_id`, task).Scan(&out.project, &out.po, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil || stopped != 0 {
		return out, false, err
	}
	var source, kind, status, diagnostic, agent string
	var payload []byte
	err = tx.QueryRow(`SELECT id,source_id,kind,status,COALESCE(diagnostic,''),agent_id,result FROM jobs WHERE task_id=? ORDER BY rowid DESC LIMIT 1`, task).Scan(&out.failed, &source, &kind, &status, &diagnostic, &agent, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if kind != "po_followup" || status != "completed" || agent != out.po || diagnostic != legacyChildProgressDiagnostic {
		return out, false, nil
	}
	inspector, yes := s.runtimeSetup().(runtimeapi.LegacyParentHoldProgressInspector)
	if !yes || !inspector.IsLegacyParentHoldProgress(context.Background(), payload, out.project) {
		return out, false, nil
	}
	j := job{ID: out.failed, Task: task, Project: out.project}
	out.assignment, err = s.poAssignmentSource(tx, j, out.po)
	if errors.Is(err, errWorkflow) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	var provenance, conflicts int
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM po_followups f JOIN messages m ON m.id=f.source_id JOIN jobs prior ON prior.id=f.trigger_id WHERE f.source_id=? AND f.phase='assigned' AND f.assignment_id=? AND m.task_id=? AND m.project_id=? AND m.recipient=? AND prior.task_id=m.task_id AND prior.project_id=m.project_id AND prior.agent_id=? AND prior.status='completed' AND COALESCE(prior.diagnostic,'')=''),(SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM task_holds WHERE task_id=? AND status='active')+(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')+(SELECT count(*) FROM po_followups WHERE trigger_id=?)+(SELECT count(*) FROM po_work_items i JOIN jobs x ON x.task_id=i.child_task_id WHERE i.parent_task_id=? AND x.status IN ('pending','submitted','running','uncertain'))`, source, out.assignment, task, out.project, out.po, out.po, task, task, task, out.failed, task).Scan(&provenance, &conflicts)
	return out, err == nil && provenance == 1 && conflicts == 0, err
}
