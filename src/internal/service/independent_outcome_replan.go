package service

import (
	"database/sql"
)

// reconcileExpandedIndependentOutcomes considers only the latest original wake
// for a current parent scope, even when that wake has already been replanned.
// It never reapplies the old result or changes original event deliveries.
func (s *Service) reconcileExpandedIndependentOutcomes(tx *sql.Tx) error {
	type prior struct {
		id, source, project, parent, po, assignment, fenced, uncertain, revision string
		result                                                                   []byte
	}
	jobs, err := querySlice(tx, `SELECT j.id,j.source_id,j.project_id,j.task_id,j.agent_id,w.assignment_id,w.fenced_job_id,w.uncertain_job_id,w.goal_revision,j.result
 FROM po_independent_outcome_wakes w JOIN jobs j ON j.source_id=w.source_id AND j.task_id=w.parent_task_id
 WHERE j.kind='po_followup' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND j.result IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_wakes next
  JOIN jobs newer ON newer.source_id=next.source_id AND newer.task_id=next.parent_task_id
  WHERE newer.rowid>j.rowid AND newer.kind='po_followup' AND newer.project_id=j.project_id AND newer.agent_id=j.agent_id
  AND next.parent_task_id=w.parent_task_id AND next.assignment_id=w.assignment_id AND next.goal_revision=w.goal_revision
  AND next.fenced_job_id=w.fenced_job_id AND next.uncertain_job_id=w.uncertain_job_id
  AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_replans generated WHERE generated.retry_source_id=next.source_id))
 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_replans r WHERE r.original_source_id=w.source_id OR r.retry_source_id=w.source_id)
 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_proposals p WHERE p.job_id=j.id)
 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_children c WHERE c.source_id=w.source_id)
 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_storage_failures f WHERE f.wake_source_id=w.source_id)
 ORDER BY j.rowid`, func(rows *sql.Rows) (prior, error) {
		var p prior
		e := rows.Scan(&p.id, &p.source, &p.project, &p.parent, &p.po, &p.assignment, &p.fenced, &p.uncertain, &p.revision, &p.result)
		return p, e
	})
	if err != nil {
		return err
	}
	for _, p := range jobs {
		result, e := decodePersistedResult(p.result)
		if e != nil {
			continue
		}
		if len(result.Attachments) != 0 || len(result.Actions) != 1 || result.Actions[0].Type != "report_progress" {
			continue
		}
		j := job{ID: p.id, Source: p.source, Project: p.project, Task: p.parent, Agent: p.po, Kind: "po_followup"}
		scope, ok, e := parentOutcomeScopeFor(tx, j)
		if e != nil {
			return e
		}
		if !ok || scope.assignment != p.assignment || scope.fenced != p.fenced || scope.uncertain != p.uncertain || scope.revision != p.revision {
			continue
		}
		events, e := independentOutcomeEventsForDelivery(tx, j, scope.excludedChild, p.source)
		if e != nil {
			return e
		}
		var total int
		if e = tx.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=? AND parent_task_id=?`, p.source, p.parent).Scan(&total); e != nil {
			return e
		}
		if total == 0 || len(events) != total {
			continue
		}
		issues, _, e := parentOutcomeIssues(tx, j)
		if e != nil {
			return e
		}
		fresh := make([]parentOutcomeIssue, 0, len(issues))
		for _, issue := range issues {
			var exists bool
			if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_issues WHERE source_id=? AND tracker=? AND issue_id=? AND worker_id=?)`, p.source, issue.source, issue.id, issue.worker).Scan(&exists); e != nil {
				return e
			}
			if !exists {
				fresh = append(fresh, issue)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		retry := newID()
		if e = s.enqueueIndependentParentOutcomeEvents(tx, p.project, p.parent, p.po, retry, scope, events, fresh); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_independent_outcome_replans(original_source_id,retry_source_id) VALUES(?,?)`, p.source, retry); e != nil {
			return e
		}
	}
	return nil
}
