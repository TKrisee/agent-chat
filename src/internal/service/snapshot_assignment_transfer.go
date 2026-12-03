package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

const supersededSnapshotWork = "superseded_snapshot_work"
const snapshotTransferDiagnostic = "Snapshot assignment superseded before start by a transfer to an eligible worker."

type snapshotTransferCandidate struct {
	Child, Issue, Worker, WorkerName, Job, Brief, Snapshot, Fence string
}

// This inventory is also checked in the result transaction. A candidate
// remains tied to its first dispatch and an independently fenced worker.
func snapshotTransferCandidates(tx *sql.Tx, po, project, parent string) ([]snapshotTransferCandidate, error) {
	return querySlice(tx, `
		SELECT child.id,i.issue_id,old.agent_id,worker.name,old.id,i.brief,b.id,
			(SELECT fence.id FROM jobs fence WHERE fence.agent_id=old.agent_id AND fence.project_id=p.id
				AND fence.id<>old.id AND fence.kind='work' AND fence.status='uncertain' ORDER BY fence.rowid DESC LIMIT 1)
		FROM backlog_snapshots b
		JOIN authorized_root_backlog_intakes g ON g.origin_id=b.grant_origin AND g.project_id=b.project_id AND g.po_id=b.po_id
		JOIN root_backlog_grants grant_row ON grant_row.origin_id=g.origin_id AND grant_row.goal_revision=b.goal_revision
		JOIN projects p ON p.id=b.project_id AND p.po_id=b.po_id AND p.stopped=0
		JOIN tasks parent ON parent.id=b.parent_id AND parent.project_id=p.id AND parent.owner_id=p.po_id AND parent.status='assigned'
		JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id AND i.disposition='ready'
		JOIN po_work_items wi ON wi.parent_task_id=parent.id AND wi.child_task_id=i.child_id
		JOIN tasks child ON child.id=i.child_id AND child.project_id=p.id AND child.owner_id=i.worker_id AND child.status='queued'
		JOIN jobs old ON old.task_id=child.id AND old.project_id=p.id AND old.agent_id=child.owner_id AND old.kind='work'
			AND old.status='pending' AND COALESCE(old.diagnostic,'')='' AND old.result IS NULL
		JOIN agents worker ON worker.id=old.agent_id AND worker.project_id=p.id AND worker.role='worker'
		JOIN messages input ON input.id=old.source_id AND input.task_id=child.id AND input.project_id=p.id
			AND input.sender=p.po_id AND input.recipient=worker.id AND input.role='po' AND input.text=i.brief
		WHERE b.po_id=? AND b.project_id=? AND b.parent_id=? AND b.status='planning'
		AND EXISTS(SELECT 1 FROM jobs fence WHERE fence.agent_id=old.agent_id AND fence.project_id=p.id
			AND fence.id<>old.id AND fence.kind='work' AND fence.status='uncertain')
		AND NOT EXISTS(SELECT 1 FROM jobs sibling WHERE sibling.task_id=child.id AND sibling.id<>old.id)
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases lease WHERE lease.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM clean_workspace_jobs clean WHERE clean.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM project_workspace_jobs workspace WHERE workspace.job_id=old.id AND workspace.created=1)
		AND NOT EXISTS(SELECT 1 FROM workspace_receipt_recoveries recovery WHERE recovery.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM worker_reference_inputs reference WHERE reference.source_id=old.source_id)
		AND NOT EXISTS(SELECT 1 FROM backlog_preparation_delivery_inputs evidence WHERE evidence.child_id=child.id)
		AND NOT EXISTS(SELECT 1 FROM one_shot_workers once WHERE once.agent_id=worker.id)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (parent.id,child.id) AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (parent.id,child.id) AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM project_workspace_roots external WHERE external.project_id=p.id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (parent.id,child.id))
			OR (r.kind='agent' AND r.id IN (worker.id,p.po_id)) OR (r.kind='job' AND r.id=old.id))
		AND NOT EXISTS(SELECT 1 FROM backlog_distinct_scopes scope WHERE scope.snapshot_id=b.id AND scope.issue_id=i.issue_id)
		AND NOT EXISTS(SELECT 1 FROM snapshot_work_transfers transfer WHERE transfer.child_id=child.id)
		AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.id=old.id AND `+lateSnapshotScopeDeferred+`)
		ORDER BY i.ordinal LIMIT 24`, func(rows *sql.Rows) (snapshotTransferCandidate, error) {
		var c snapshotTransferCandidate
		err := rows.Scan(&c.Child, &c.Issue, &c.Worker, &c.WorkerName, &c.Job, &c.Brief, &c.Snapshot, &c.Fence)
		return c, err
	}, po, project, parent)
}

type snapshotTransferDestination struct {
	ID, Name string
}

func snapshotTransferDestinations(tx *sql.Tx, project string) ([]snapshotTransferDestination, error) {
	type row struct {
		snapshotTransferDestination
		state workerDispatchState
	}
	rows, err := querySlice(tx, `SELECT a.id,a.name,`+workerDispatchFences+`
		FROM agents a WHERE a.project_id=? AND a.role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
		AND NOT EXISTS(SELECT 1 FROM one_shot_workers one WHERE one.agent_id=a.id)
		AND NOT EXISTS(SELECT 1 FROM jobs active WHERE active.agent_id=a.id AND active.status IN ('submitted','running'))
		AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults wf WHERE wf.agent_id=a.id AND wf.project_id=a.project_id)
		AND NOT EXISTS(SELECT 1 FROM agent_model_providers ap WHERE ap.agent_id=a.id AND NOT EXISTS
			(SELECT 1 FROM local_model_providers lp WHERE lp.id=ap.provider AND lp.enabled=1 AND lp.port=ap.port))
		ORDER BY a.id`, func(rows *sql.Rows) (row, error) {
		var d row
		err := rows.Scan(&d.ID, &d.Name, &d.state.bound, &d.state.uncertain, &d.state.reviewPending)
		return d, err
	}, project)
	if err != nil {
		return nil, err
	}
	var destinations []snapshotTransferDestination
	for _, d := range rows {
		if !d.state.bound && !d.state.uncertain && !d.state.reviewPending {
			destinations = append(destinations, d.snapshotTransferDestination)
		}
	}
	return destinations, nil
}

func (s *Service) transferSnapshotWork(tx *sql.Tx, j job, po agent, action runtimeapi.Action) error {
	if !runtimeapi.SnapshotTransferAllowed(j.Request) || !runtimeapi.SnapshotTransferActionShape(action) ||
		j.Project != action.Project || !clientID.MatchString(action.Task) || !clientID.MatchString(action.Recipient) {
		return workItemPlanning("snapshot transfer requires an exact child and destination worker in the current project")
	}
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	var destination string
	err := tx.QueryRow(`SELECT new_worker_id FROM snapshot_work_transfers WHERE child_id=? AND project_id=? AND parent_id=? AND po_id=?`,
		action.Task, j.Project, j.Task, po.ID).Scan(&destination)
	if err == nil {
		if destination == action.Recipient {
			return nil
		}
		return workItemPlanning("snapshot child already has a transfer")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	candidates, err := snapshotTransferCandidates(tx, po.ID, j.Project, j.Task)
	if err != nil {
		return err
	}
	var item snapshotTransferCandidate
	for _, c := range candidates {
		if c.Child == action.Task {
			item = c
			break
		}
	}
	if item.Job == "" || action.Recipient == item.Worker {
		return workItemPlanning("snapshot child is not an eligible never-started dispatch")
	}
	destinations, err := snapshotTransferDestinations(tx, j.Project)
	if err != nil {
		return err
	}
	eligible := false
	for _, target := range destinations {
		if target.ID == action.Recipient {
			eligible = true
			break
		}
	}
	if !eligible {
		return workItemPlanning("destination worker is not currently eligible for an independent dispatch")
	}
	target, err := getAgent(tx, action.Recipient)
	if err != nil {
		return err
	}
	var enqueued int64
	if err := tx.QueryRow(`SELECT enqueued_at FROM job_timing WHERE job_id=? AND settled_at IS NULL`, item.Job).Scan(&enqueued); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return workItemPlanning("original snapshot dispatch timing is unavailable")
		}
		return err
	}
	updated, err := tx.Exec(`UPDATE jobs SET kind=?,status='completed',diagnostic=?
		WHERE id=? AND status='pending' AND kind='work' AND result IS NULL
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=jobs.id)`, supersededSnapshotWork, snapshotTransferDiagnostic, item.Job)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return workItemPlanning("original snapshot dispatch no longer permits transfer")
	}
	if _, err := tx.Exec(`UPDATE tasks SET owner_id=? WHERE id=? AND status='queued' AND owner_id=?`, target.ID, item.Child, item.Worker); err != nil {
		return err
	}
	source := newID()
	if err := addMessage(tx, source, po.ID, target.ID, "po", item.Brief, j.Project, item.Child); err != nil {
		return err
	}
	if err := s.enqueue(tx, target, j.Project, item.Child, source, "work", item.Brief); err != nil {
		return err
	}
	if err := s.bindCleanWorkspace(tx, j.Project, target.ID, source); err != nil {
		return err
	}
	var replacement string
	if err := tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='work'`, source).Scan(&replacement); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO snapshot_work_transfers
		(child_id,snapshot_id,project_id,parent_id,po_id,transfer_job_id,old_job_id,new_job_id,
		 old_worker_id,new_worker_id,old_kind,old_status,old_enqueued_at,transferred_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,'work','pending',?,?)`, item.Child, item.Snapshot, j.Project, j.Task,
		po.ID, j.ID, item.Job, replacement, item.Worker, target.ID, enqueued, now()); err != nil {
		return err
	}
	return workflowNotice(tx, j.Project, "snapshot-transfer:"+item.Job, "The project owner transferred a snapshot assignment before it started. The replacement uses a fresh workspace.")
}
