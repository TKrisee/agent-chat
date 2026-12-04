package service

import (
	"database/sql"
	"errors"
	"fmt"
)

const restoreBacklogApprovalPrefix = "Restore saved backlog scheduling after approval callback "

type backlogApprovalContinuation struct{ snapshot, project, po, callback string }

// A historical rejection does not prove what the parent state was before
// completion. An operator can explicitly restore only this pinned plan.
func eligibleBacklogApprovalContinuation(tx *sql.Tx, task string) (out backlogApprovalContinuation, ok bool, err error) {
	err = tx.QueryRow(`SELECT b.id,b.project_id,b.po_id,j.id
		FROM backlog_snapshots b JOIN tasks t ON t.id=b.parent_id AND t.status='blocked'
		JOIN jobs j ON j.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=t.id ORDER BY latest.rowid DESC LIMIT 1)
			AND j.project_id=b.project_id AND j.agent_id=b.po_id AND j.kind='approval_approved'
			AND j.status='completed' AND j.result IS NOT NULL AND j.diagnostic=?
		JOIN job_attempt_timing attempt ON attempt.job_id=j.id AND attempt.ordinal=(SELECT max(x.ordinal) FROM job_attempt_timing x WHERE x.job_id=j.id)
			AND attempt.invoked_at IS NOT NULL AND attempt.returned_at>=attempt.invoked_at
			AND attempt.settled_at>=attempt.returned_at AND attempt.outcome='completed'
		JOIN workflow_notices blocked ON blocked.event_key='blocked:'||j.id AND blocked.project_id=b.project_id
		JOIN messages source ON source.id=j.source_id AND source.task_id=t.id AND source.project_id=b.project_id
			AND source.sender='operator' AND source.recipient=b.po_id AND source.role='operator' AND source.room_id='dm:'||min('operator',b.po_id)||':'||max('operator',b.po_id)
		WHERE t.id=? AND b.status='planning'
		AND (SELECT count(*) FROM approvals a LEFT JOIN approval_origins o ON o.approval_id=a.id
			LEFT JOIN approval_decision_notes n ON n.approval_id=a.id
			WHERE a.task_id=t.id AND a.project_id=b.project_id AND a.requested_by=b.po_id AND a.status='approved'
			AND (o.approval_id IS NULL OR o.decision_id=source.id)
			AND EXISTS(SELECT 1 FROM approval_deliveries d WHERE d.approval_id=a.id)
			AND source.text='Operator approved “'||a.title||'”.'||char(10)||a.body||
				CASE WHEN COALESCE(n.note,'')<>'' THEN char(10)||char(10)||'Operator decision note: '||n.note ELSE '' END)=1
		AND EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND NOT EXISTS(SELECT 1 FROM jobs active WHERE active.task_id=t.id AND active.status IN ('pending','submitted','running','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_approval_continuations c WHERE c.failed_job_id=j.id)`,
		rejectedBacklogFollowup, task).Scan(&out.snapshot, &out.project, &out.po, &out.callback)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	ok, err = backlogSnapshotCurrentAtParentStatus(tx, out.snapshot, "blocked")
	return out, ok, err
}

func (s *Service) restoreBacklogApprovalContinuation(tx *sql.Tx, task, id, note string) error {
	recovery, eligible, err := eligibleBacklogApprovalContinuation(tx, task)
	if err != nil {
		return err
	}
	if !eligible || note != restoreBacklogApprovalPrefix+recovery.callback {
		return fmt.Errorf("%w: saved backlog recovery requires the exact recorded rejected approval callback and a current unheld plan", errConflict)
	}
	if err = addMessage(tx, id, operator, recovery.po, "operator", note, recovery.project, task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO backlog_approval_continuations(failed_job_id,source_id) VALUES(?,?)`, recovery.callback, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=? AND status='blocked'`, task); err != nil {
		return err
	}
	if err = workflowNotice(tx, recovery.project, "backlog-decision-restored:"+recovery.callback,
		"Saved backlog scheduling was restored on the existing plan. The rejected approval response was not applied or retried. Existing worker fences and dependencies still apply."); err != nil {
		return err
	}
	return s.reconcileProjectWakes(tx, recovery.project)
}
