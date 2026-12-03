package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

// The PO explicitly paired both tracker identities before the later claim.
const lateSnapshotScopePrefix = `EXISTS(SELECT 1 FROM snapshot_late_scope_links link WHERE link.original_job_id=`
const lateSnapshotScopeSuffix = `)`

const lateSnapshotScopeDeferred = lateSnapshotScopePrefix + "j.id" + lateSnapshotScopeSuffix
const lateSnapshotEarlierWorkDeferred = lateSnapshotScopePrefix + "lane.id" + lateSnapshotScopeSuffix

const lateSuccessorScopePrefix = `EXISTS(SELECT 1 FROM snapshot_late_scope_links link
	JOIN jobs original ON original.id=link.original_job_id
	JOIN backlog_snapshots snapshot ON snapshot.id=link.snapshot_id
	WHERE link.later_child_id=`
const lateSuccessorScopeSuffix = ` AND (
		EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (original.task_id,snapshot.parent_id) AND h.status='active')
		OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=original.task_id OR (a.task_id=snapshot.parent_id AND a.status='pending'))
		OR EXISTS(SELECT 1 FROM worker_reference_inputs ref WHERE ref.source_id=original.source_id)
		OR EXISTS(SELECT 1 FROM message_attachments ref WHERE ref.message_id=original.source_id)))`

const lateSuccessorScopeDeferred = lateSuccessorScopePrefix + "j.task_id" + lateSuccessorScopeSuffix
const lateSuccessorEarlierWorkDeferred = lateSuccessorScopePrefix + "lane.task_id" + lateSuccessorScopeSuffix

func lateSnapshotWorkDeferred(tx *sql.Tx, id string) (bool, error) {
	var deferred bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id=? AND (`+lateSnapshotScopeDeferred+` OR `+lateSuccessorScopeDeferred+`))`, id).Scan(&deferred)
	return deferred, err
}

func savedScopeOriginalJob(tx *sql.Tx, j job, a runtimeapi.Action) (string, error) {
	if a.SavedSnapshotID == "" && a.SavedSnapshotRevision == "" && a.SavedSnapshotEvidence == "" && a.SavedSnapshotIdentity == "" && a.SavedSnapshotCriteria == "" {
		return "", nil
	}
	if a.Type != "queue_work_item" || !runtimeapi.SnapshotEvidenceKind(a.SavedSnapshotEvidence) || len(a.SavedSnapshotIdentity) != 64 || a.SavedSnapshotCriteria != "" || !j.Request.InitialProjectPlan || j.Request.IsolatedDirectAssignment ||
		j.Request.IndependentParentOutcome || !clientID.MatchString(a.SavedSnapshotID) || a.SavedSnapshotRevision == "" || len(a.SavedSnapshotRevision) > 128 ||
		!backlogIssueID.MatchString(a.ExternalIssueID) || !issueSourcePattern.MatchString(a.ExternalIssueSource) ||
		!issueRolePattern.MatchString(a.ExternalIssueRole) {
		return "", workItemPlanning("saved snapshot overlap requires an exact snapshot, issue revision and tracked work identity")
	}
	var bound bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_external_identities attested
		WHERE attested.snapshot_id=? AND attested.issue_id=? AND attested.revision=? AND attested.provider=? AND attested.binding=?)`,
		a.SavedSnapshotID, a.ExternalIssueID, a.SavedSnapshotRevision, a.ExternalIssueSource, a.SavedSnapshotIdentity).Scan(&bound)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", workItemPlanning("tracker provider, project and canonical issue identity require matching authenticated snapshot attestation")
	}
	return untouchedSavedScopeJob(tx, j, a.SavedSnapshotID, a.ExternalIssueID, a.SavedSnapshotRevision)
}

func untouchedSavedScopeJob(tx *sql.Tx, j job, snapshot, issue, revision string) (string, error) {
	current, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil {
		return "", err
	}
	if !current {
		return "", workItemPlanning("saved snapshot scope is no longer current")
	}
	var old string
	err = tx.QueryRow(`SELECT old.id FROM backlog_snapshots b JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id
		LEFT JOIN snapshot_staffing_current staff ON staff.snapshot_id=i.snapshot_id AND staff.issue_id=i.issue_id
		JOIN tasks t ON t.id=i.child_id AND t.project_id=b.project_id AND t.status='queued' AND t.owner_id=COALESCE(staff.new_worker_id,i.worker_id)
		JOIN jobs old ON old.task_id=t.id AND old.project_id=b.project_id AND old.agent_id=t.owner_id
			AND old.kind='work' AND old.status='pending' AND old.result IS NULL AND COALESCE(old.diagnostic,'')=''
		JOIN messages input ON input.id=old.source_id AND input.task_id=t.id AND input.project_id=b.project_id
			AND input.sender=b.po_id AND input.recipient=old.agent_id AND input.role='po' AND input.text=i.brief
		WHERE b.id=? AND b.project_id=? AND b.po_id=? AND i.issue_id=? AND i.revision=? AND i.disposition='ready'
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_distinct_scopes scope WHERE scope.snapshot_id=b.id AND scope.issue_id=i.issue_id)
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>old.id)
		AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases reuse WHERE reuse.job_id=old.id)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (t.id,b.parent_id) AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id OR (a.task_id=b.parent_id AND a.status='pending'))
		AND NOT EXISTS(SELECT 1 FROM worker_reference_inputs ref WHERE ref.source_id=old.source_id)
		AND NOT EXISTS(SELECT 1 FROM message_attachments ref WHERE ref.message_id=old.source_id)
		AND NOT EXISTS(SELECT 1 FROM project_workspace_jobs workspace WHERE workspace.job_id=old.id AND workspace.created=1)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='job' AND r.id=old.id) OR (r.kind='task' AND r.id=t.id))`,
		snapshot, j.Project, j.Agent, issue, revision).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return "", workItemPlanning("saved snapshot work has changed, was attempted, or has protected inputs or approvals; reconcile its recorded scope before dispatch")
	}
	return old, err
}

func linkSavedScope(tx *sql.Tx, j job, a runtimeapi.Action, old, child string, admitted bool) error {
	if old == "" {
		return nil
	}
	if !admitted {
		var linked bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_late_scope_links WHERE original_job_id=? AND later_child_id=? AND evidence_kind=? AND identity_binding=?)`,
			old, child, a.SavedSnapshotEvidence, a.SavedSnapshotIdentity).Scan(&linked)
		if err != nil || linked {
			return err
		}
		if a.SavedSnapshotEvidence != "implementation" {
			return workItemPlanning("validation identity must be pinned before original dispatch")
		}
		proof, ok, err := distinctAcceptedTask(tx, j.Project, j.Agent, child)
		if err != nil {
			return err
		}
		if !ok {
			return workItemPlanning("existing implementation has no exact accepted receipt to attest")
		}
		var attested bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_external_identities WHERE snapshot_id=? AND issue_id=? AND binding=?
			AND legacy_child_id=? AND legacy_work_id=? AND legacy_report_id=?)`,
			a.SavedSnapshotID, a.ExternalIssueID, a.SavedSnapshotIdentity, child, proof.work, proof.report).Scan(&attested)
		if err != nil {
			return err
		}
		if !attested {
			return workItemPlanning("existing implementation requires the operator's exact child, work and report identity attestation")
		}
	}
	var implementationReport sql.NullString
	if a.SavedSnapshotEvidence == "validation" {
		var implementationChild, implementationJob string
		err := tx.QueryRow(`SELECT later_child_id,work_job_id FROM snapshot_late_scope_links
			WHERE original_job_id=? AND snapshot_id=? AND issue_id=? AND revision=? AND source=? AND identity_binding=? AND evidence_kind='implementation'`,
			old, a.SavedSnapshotID, a.ExternalIssueID, a.SavedSnapshotRevision, a.ExternalIssueSource, a.SavedSnapshotIdentity).Scan(&implementationChild, &implementationJob)
		if errors.Is(err, sql.ErrNoRows) {
			return workItemPlanning("link the exact implementation before admitting separate saved scope validation")
		}
		if err != nil {
			return err
		}
		proof, ok, err := distinctAcceptedTask(tx, j.Project, j.Agent, implementationChild)
		if err != nil {
			return err
		}
		if !ok || proof.work != implementationJob {
			return workItemPlanning("accept the exact implementation before admitting separate saved scope validation")
		}
		var unfinished bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_late_scope_links prior
			WHERE prior.original_job_id=? AND prior.evidence_kind='validation' AND prior.later_child_id<>?
			AND NOT EXISTS(SELECT 1 FROM accepted_task_reports accepted JOIN tasks finished ON finished.id=accepted.task_id
				WHERE finished.id=prior.later_child_id AND finished.status='completed'))`, old, child).Scan(&unfinished)
		if err != nil {
			return err
		}
		if unfinished {
			return workItemPlanning("reconcile the current validation result before admitting another independent validation")
		}

		implementationReport = sql.NullString{String: proof.report, Valid: true}
	}
	result, err := tx.Exec(`INSERT INTO snapshot_late_scope_links
		SELECT ?,?,?,?,?,tracked.source,tracked.work_role,?,work.id,?,?,?
		FROM project_tracked_issue_work tracked JOIN jobs work ON work.task_id=tracked.child_task_id AND work.project_id=tracked.project_id AND work.kind='work'
		JOIN tasks child ON child.id=tracked.child_task_id
		WHERE tracked.project_id=? AND tracked.source=? AND tracked.issue_id=? AND tracked.work_role=? AND tracked.child_task_id=?
		AND (? OR ?='implementation')
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=child.id AND other.kind='work' AND other.id<>work.id)
		AND EXISTS(SELECT 1 FROM tasks newer JOIN jobs older ON older.id=? JOIN tasks previous ON previous.id=older.task_id
			WHERE newer.id=child_task_id AND newer.rowid>previous.rowid)
		ON CONFLICT DO NOTHING`,
		a.SavedSnapshotID, a.ExternalIssueID, a.SavedSnapshotRevision, old, child, j.ID, a.SavedSnapshotEvidence, implementationReport, a.SavedSnapshotIdentity,
		j.Project, a.ExternalIssueSource, a.ExternalIssueID, a.ExternalIssueRole, child, admitted, a.SavedSnapshotEvidence, old)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var linked bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_late_scope_links WHERE original_job_id=? AND later_child_id=? AND snapshot_id=? AND revision=? AND evidence_kind=?)`, old, child, a.SavedSnapshotID, a.SavedSnapshotRevision, a.SavedSnapshotEvidence).Scan(&linked); err != nil || linked {
			return err
		}
		return workItemPlanning("need a newer exact tracked assignment; validation must be pinned when admitted and implementation can be linked only once")
	}
	return workflowNotice(tx, j.Project, "saved-snapshot-overlap:"+old,
		"An older unstarted saved assignment for "+a.ExternalIssueID+" is deferred because the project owner linked overlapping tracked work. Preserve its brief and history; scope remaining validation separately without treating the saved acceptance as complete.")
}
