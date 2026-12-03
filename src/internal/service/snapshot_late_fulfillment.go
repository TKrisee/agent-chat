package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

func (s *Service) fulfillSnapshotScope(tx *sql.Tx, j job, a runtimeapi.Action) error {
	if !runtimeapi.SnapshotFulfillmentAllowed(j.Request) || !runtimeapi.SnapshotFulfillmentShape(a) || a.Project != j.Project {
		return workItemPlanning("saved snapshot fulfillment requires an ordinary current project owner follow-up")
	}
	current, err := projectPlanCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current {
		return workItemPlanning("project owner assignment is no longer current")
	}
	var issue, brief, identity string
	err = tx.QueryRow(`SELECT i.issue_id,i.brief,identity.binding
		FROM backlog_snapshot_issues i JOIN backlog_snapshots b ON b.id=i.snapshot_id
		JOIN snapshot_external_identities identity ON identity.snapshot_id=i.snapshot_id AND identity.issue_id=i.issue_id AND identity.revision=i.revision
		WHERE b.id=? AND b.project_id=? AND b.po_id=? AND i.revision=? AND i.child_id=?`,
		a.SavedSnapshotID, j.Project, j.Agent, a.SavedSnapshotRevision, a.Task).Scan(&issue, &brief, &identity)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("original saved assignment and issue revision did not match")
	}
	if err != nil {
		return err
	}
	if a.SavedSnapshotIdentity != identity || a.SavedSnapshotCriteria != snapshotIdentityDigest(identity, a.SavedSnapshotRevision, brief) {
		return workItemPlanning("explicitly attest full acceptance for the authenticated issue and exact immutable original criteria")
	}

	var prior bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_late_scope_fulfillments f
		JOIN jobs original ON original.id=f.original_job_id WHERE original.task_id=?
		AND f.implementation_report_id=? AND f.validation_report_id=? AND f.criteria_digest=? AND f.attestation=?)`,
		a.Task, a.DependsOn[0], a.DependsOn[1], a.SavedSnapshotCriteria, a.Body).Scan(&prior); err != nil {
		return err
	}
	if prior {
		return nil
	}
	original, err := untouchedSavedScopeJob(tx, j, a.SavedSnapshotID, issue, a.SavedSnapshotRevision)
	if err != nil {
		return err
	}

	type linkedEvidence struct {
		kind, source, child, work, implementationReport string
	}
	evidence, err := querySlice(tx, `SELECT link.evidence_kind,link.source,link.later_child_id,link.work_job_id,COALESCE(link.implementation_report_id,'')
		FROM snapshot_late_scope_links link
		JOIN accepted_task_reports accepted ON accepted.task_id=link.later_child_id AND accepted.message_id IN (?,?)
		JOIN project_tracked_issue_work tracked ON tracked.project_id=? AND tracked.issue_id=link.issue_id
			AND tracked.source=link.source AND tracked.work_role=link.work_role AND tracked.child_task_id=link.later_child_id
		WHERE link.original_job_id=? AND link.snapshot_id=? AND link.issue_id=? AND link.revision=? AND link.identity_binding=?
		ORDER BY link.evidence_kind`, func(r *sql.Rows) (linkedEvidence, error) {
		var v linkedEvidence
		err := r.Scan(&v.kind, &v.source, &v.child, &v.work, &v.implementationReport)
		return v, err
	}, a.DependsOn[0], a.DependsOn[1], j.Project, original, a.SavedSnapshotID, issue, a.SavedSnapshotRevision, identity)
	if err != nil {
		return err
	}
	if len(evidence) != 2 || evidence[0].kind != "implementation" || evidence[1].kind != "validation" ||
		evidence[0].source != evidence[1].source || evidence[1].implementationReport != a.DependsOn[0] {
		return workItemPlanning("need exact PO-accepted implementation and validation from separately linked work under the same tracker identity")
	}
	for i, linked := range evidence {
		proof, ok, err := distinctAcceptedTask(tx, j.Project, j.Agent, linked.child)
		if err != nil {
			return err
		}
		if !ok || proof.work != linked.work || proof.report != a.DependsOn[i] {
			return workItemPlanning("need exact PO-accepted " + linked.kind + " receipt from the pinned work assignment")
		}
	}
	var unfinished bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_late_scope_links link JOIN tasks t ON t.id=link.later_child_id
		WHERE link.original_job_id=? AND (t.status<>'completed' OR EXISTS(SELECT 1 FROM jobs active
			WHERE active.task_id=t.id AND active.status IN ('pending','submitted','running','uncertain'))))`, original).Scan(&unfinished)
	if err != nil {
		return err
	}
	if unfinished {
		return workItemPlanning("reconcile remaining linked work before fulfilling the saved snapshot scope")
	}

	if _, err = tx.Exec(`INSERT INTO snapshot_late_scope_fulfillments VALUES(?,?,?,?,?,?)`,
		original, j.ID, a.DependsOn[0], a.DependsOn[1], a.SavedSnapshotCriteria, a.Body); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Satisfied by cited PO-accepted receipts; original worker was never invoked.' WHERE id=?`, original); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE tasks SET status='completed' WHERE id=?`, a.Task); err != nil {
		return err
	}
	if err = workflowNotice(tx, j.Project, "saved-snapshot-fulfillment:"+original,
		"The project owner marked the original unstarted assignment for "+issue+" fulfilled by its accepted implementation and validation reports "+a.DependsOn[0]+" and "+a.DependsOn[1]+". The original worker was never invoked."); err != nil {
		return err
	}
	if err = s.admitBacklogReady(tx, a.SavedSnapshotID); err != nil {
		return err
	}
	return s.maybeFollowParent(tx, job{ID: original, Task: a.Task, Project: j.Project})
}
