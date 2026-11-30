package service

import (
	"database/sql"
	"errors"
	"fmt"
)

const legacyPlanRowsDiagnostic = "invalid runtime result: assignment plan requires unique work row keys"

const legacyPlanCommunicationsDiagnostic = "invalid runtime result: assignment plan cannot mix post_group with staffing and dispatch"

// recoverLegacyPlanCommunications applies only the saved, pre-effect result of
// the precise legacy communications rejection. It never invokes a runner.
func (s *Service) recoverLegacyPlanCommunications(tx *sql.Tx, project string) error {
	jobs, err := querySlice(tx, `SELECT j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),j.source_id,j.kind,j.status,j.request FROM jobs j JOIN direct_root_assignments d ON d.task_id=j.task_id AND d.assignment_id=j.source_id AND d.project_id=j.project_id AND d.po_id=j.agent_id JOIN projects p ON p.id=j.project_id AND p.po_id=j.agent_id AND p.stopped=0 JOIN tasks t ON t.id=j.task_id AND t.owner_id=j.agent_id AND t.status='blocked' JOIN messages origin ON origin.id=d.origin_id JOIN jobs root_job ON root_job.id=d.root_job_id AND root_job.agent_id='root' AND root_job.kind='operator_message' AND root_job.status='completed' AND COALESCE(root_job.diagnostic,'')='' AND root_job.source_id=d.origin_id WHERE (?='' OR j.project_id=?) AND j.kind='assignment' AND j.status='completed' AND j.diagnostic=? AND j.result IS NOT NULL AND (NOT EXISTS(SELECT 1 FROM po_assignment_plan_recoveries r WHERE r.job_id=j.id) OR EXISTS(SELECT 1 FROM po_assignment_plan_recoveries r WHERE r.job_id=j.id AND r.outcome='rejected' AND r.original_diagnostic=j.diagnostic AND r.reason=? AND NOT EXISTS(SELECT 1 FROM po_assignment_plan_row_retries retry WHERE retry.job_id=j.id))) AND NOT EXISTS(SELECT 1 FROM po_assignment_plans plan WHERE plan.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM po_work_items w WHERE w.parent_task_id=j.task_id) AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=j.task_id AND other.id<>j.id) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=j.task_id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=j.task_id AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM messages m JOIN messages src ON src.id=j.source_id WHERE m.task_id=j.task_id AND m.sender=j.agent_id AND m.seq>src.seq) AND NOT EXISTS(SELECT 1 FROM direct_root_assignments later JOIN messages later_origin ON later_origin.id=later.origin_id WHERE later.project_id=j.project_id AND later.task_id<>j.task_id AND later_origin.seq>origin.seq) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='job' AND r.id=j.id) OR (r.kind='task' AND r.id=j.task_id) OR (r.kind='agent' AND r.id=j.agent_id)) ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project, legacyPlanCommunicationsDiagnostic, legacyPlanRowsDiagnostic)
	if err != nil {
		return err
	}
	for _, raw := range jobs {
		var retry int
		if err = tx.QueryRow(`SELECT count(*) FROM po_assignment_plan_recoveries WHERE job_id=? AND outcome='rejected' AND original_diagnostic=? AND reason=?`, raw.ID, legacyPlanCommunicationsDiagnostic, legacyPlanRowsDiagnostic).Scan(&retry); err != nil {
			return err
		}
		if err = raw.decodeRequest(); err != nil {
			if e := rejectLegacyPlanAttempt(tx, raw.ID, "stored request is invalid", retry != 0); e != nil {
				return e
			}
			continue
		}
		j := raw.job
		var payload []byte
		if err = tx.QueryRow(`SELECT result FROM jobs WHERE id=? AND status='completed' AND diagnostic=?`, j.ID, legacyPlanCommunicationsDiagnostic).Scan(&payload); err != nil {
			return err
		}
		result, e := decodePersistedResult(payload)
		if e != nil || len(result.Attachments) != 0 {
			if e = rejectLegacyPlanAttempt(tx, j.ID, "stored result is invalid or includes attachments", retry != 0); e != nil {
				return e
			}
			continue
		}
		if _, e = tx.Exec(`SAVEPOINT legacy_plan_recovery`); e != nil {
			return e
		}
		res, e := tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=? AND project_id=? AND owner_id=? AND status='blocked'`, j.Task, j.Project, j.Agent)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("legacy plan parent changed")
		}
		_, valid, e := directRootAssignmentValid(tx, j)
		if e != nil {
			return e
		}
		if !valid {
			if _, e = tx.Exec(`ROLLBACK TO legacy_plan_recovery`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE legacy_plan_recovery`); e != nil {
				return e
			}
			continue
		}
		if retry != 0 {
			_, e = tx.Exec(`INSERT INTO po_assignment_plan_row_retries(job_id,first_reason,outcome) VALUES(?,?,'admitted')`, j.ID, legacyPlanRowsDiagnostic)
		} else {
			_, e = tx.Exec(`INSERT INTO po_assignment_plan_recoveries(job_id,original_diagnostic,outcome) VALUES(?,?,'admitted')`, j.ID, legacyPlanCommunicationsDiagnostic)
		}
		if e != nil {
			return e
		}
		e = s.applyResult(tx, j, result, nil)
		if e != nil {
			if !errors.Is(e, errWorkflow) {
				return e
			}
			reason := e.Error()
			if _, e = tx.Exec(`ROLLBACK TO legacy_plan_recovery`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE legacy_plan_recovery`); e != nil {
				return e
			}
			if e = rejectLegacyPlanAttempt(tx, j.ID, reason, retry != 0); e != nil {
				return e
			}
			continue
		}
		var saved int
		if e = tx.QueryRow(`SELECT count(*) FROM po_assignment_plans WHERE job_id=? AND parent_task_id=? AND project_id=?`, j.ID, j.Task, j.Project).Scan(&saved); e != nil {
			return e
		}
		if saved != 1 {
			if _, e = tx.Exec(`ROLLBACK TO legacy_plan_recovery`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE legacy_plan_recovery`); e != nil {
				return e
			}
			if e = rejectLegacyPlanAttempt(tx, j.ID, "saved result did not produce an assignment plan", retry != 0); e != nil {
				return e
			}
			continue
		}
		if _, e = tx.Exec(`INSERT INTO state_feed(kind,entity) VALUES('job',?) ON CONFLICT(kind,entity) DO UPDATE SET version=excluded.version`, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`RELEASE legacy_plan_recovery`); e != nil {
			return e
		}
	}
	return nil
}

func rejectLegacyPlan(tx *sql.Tx, id, reason string) error {
	_, err := tx.Exec(`INSERT INTO po_assignment_plan_recoveries(job_id,original_diagnostic,outcome,reason) VALUES(?,?,'rejected',?)`, id, legacyPlanCommunicationsDiagnostic, reason)
	return err
}

func rejectLegacyPlanAttempt(tx *sql.Tx, id, reason string, retry bool) error {
	if !retry {
		return rejectLegacyPlan(tx, id, reason)
	}
	_, err := tx.Exec(`INSERT INTO po_assignment_plan_row_retries(job_id,first_reason,outcome,reason) VALUES(?,?,'rejected',?)`, id, legacyPlanRowsDiagnostic, reason)
	return err
}

// recoveredPlanAssignment is true only for the exact admitted legacy result.
func recoveredPlanAssignment(tx *sql.Tx, id, diagnostic string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM po_assignment_plan_recoveries r JOIN po_assignment_plans p ON p.job_id=r.job_id JOIN jobs j ON j.id=r.job_id WHERE r.job_id=? AND (r.outcome='admitted' OR (r.outcome='rejected' AND r.reason='invalid runtime result: assignment plan requires unique work row keys' AND EXISTS(SELECT 1 FROM po_assignment_plan_row_retries retry WHERE retry.job_id=r.job_id AND retry.first_reason=r.reason AND retry.outcome='admitted'))) AND r.original_diagnostic=? AND j.diagnostic=r.original_diagnostic AND p.parent_task_id=j.task_id AND p.project_id=j.project_id`, id, diagnostic).Scan(&n)
	return n == 1, err
}
