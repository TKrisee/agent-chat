package service

import (
	"database/sql"
	"fmt"
)

const independentPreapplyRoleDiagnostic = "Native output contained an action outside the recorded role; inspect the result before any new run."

const independentPreapplyAcceptedEvent = `EXISTS(SELECT 1 FROM accepted_task_reports accepted
	JOIN tasks child ON child.id=accepted.task_id AND child.status='completed'
	JOIN jobs report ON report.id=accepted.job_id AND report.task_id=child.id AND report.project_id=child.project_id
		AND report.agent_id=child.owner_id AND report.status='completed' AND COALESCE(report.diagnostic,'')=''
	WHERE accepted.job_id=e.job_id AND accepted.task_id=e.child_task_id
	AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=child.id AND h.status='active')
	AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=child.id AND a.status='pending'))`

type independentPreapplyFailure struct {
	id, source, archived, assignment, fenced, uncertain, revision string
}

// The exact role-validation diagnostic proves no structured service result was
// admitted. It does not settle the earlier runtime or its potential effects.
func readIndependentPreapplyFailure(tx *sql.Tx, j job, failedID string) (independentPreapplyFailure, error) {
	rows, err := querySlice(tx, `SELECT failed.id,failed.source_id,w.assignment_id,w.fenced_job_id,w.uncertain_job_id,w.goal_revision
		FROM jobs failed JOIN po_independent_outcome_wakes w ON w.source_id=failed.source_id AND w.parent_task_id=failed.task_id
		JOIN clean_workspace_jobs clean ON clean.job_id=failed.id AND clean.project_id=failed.project_id AND clean.agent_id=failed.agent_id
		WHERE failed.task_id=? AND failed.project_id=? AND failed.agent_id=? AND failed.kind='po_followup'
		AND failed.status='uncertain' AND failed.result IS NULL AND failed.diagnostic=? AND (?='' OR failed.id=?)
		AND EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=failed.id AND a.returned_at IS NOT NULL AND a.outcome='uncertain')
		AND EXISTS(SELECT 1 FROM po_independent_outcome_issues pin WHERE pin.source_id=failed.source_id)
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_proposals a WHERE a.job_id=failed.id)
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_children c WHERE c.source_id=failed.source_id)
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_preapply_wakes successor WHERE successor.source_id=failed.source_id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=failed.id)
		LIMIT 2`, func(row *sql.Rows) (independentPreapplyFailure, error) {
		var prior independentPreapplyFailure
		err := row.Scan(&prior.id, &prior.source, &prior.assignment, &prior.fenced, &prior.uncertain, &prior.revision)
		return prior, err
	}, j.Task, j.Project, j.Agent, independentPreapplyRoleDiagnostic, failedID, failedID)
	if err != nil || len(rows) != 1 {
		return independentPreapplyFailure{}, err
	}
	prior := rows[0]
	original, err := originalIndependentOutcomeDelivery(tx, job{ID: prior.id, Source: prior.source, Task: j.Task, Project: j.Project, Agent: j.Agent})
	if err != nil {
		return independentPreapplyFailure{}, err
	}
	prior.archived = original.source
	var reserved bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IN (?,?))`, j.Task, prior.source, prior.archived).Scan(&reserved)
	if err != nil || !reserved {
		return independentPreapplyFailure{}, err
	}
	return prior, nil
}

func (prior independentPreapplyFailure) matches(scope parentOutcomeScope) bool {
	return prior.assignment == scope.assignment && prior.fenced == scope.fenced && prior.uncertain == scope.uncertain && prior.revision == scope.revision
}

func (prior independentPreapplyFailure) filterEvents(tx *sql.Tx, events []independentOutcomeEvent) ([]independentOutcomeEvent, error) {
	valid := events[:0]
	for _, event := range events {
		var eligible bool
		err := tx.QueryRow(`SELECT `+independentPreapplyAcceptedEvent+`
			AND NOT EXISTS(SELECT 1 FROM po_parent_outcome_events old WHERE old.child_task_id=e.child_task_id AND old.delivered_source_id IN (?,?))
			AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_preapply_events WHERE event_job_id=e.job_id)
			AND EXISTS(SELECT 1 FROM job_timing fresh JOIN job_timing failed ON failed.job_id=? WHERE fresh.job_id=e.job_id AND fresh.settled_at>failed.settled_at)
			FROM po_parent_outcome_events e WHERE e.job_id=?`, prior.source, prior.archived, prior.id, event.id).Scan(&eligible)
		if err != nil {
			return nil, err
		}
		if eligible {
			valid = append(valid, event)
		}
	}
	return valid, nil
}

func (prior independentPreapplyFailure) filterIssues(tx *sql.Tx, j job, issues []parentOutcomeIssue) ([]parentOutcomeIssue, error) {
	allowed := make([]parentOutcomeIssue, 0, len(issues))
	for _, issue := range issues {
		var eligible bool
		if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues WHERE source_id=? AND tracker=? AND issue_id=?)
			AND EXISTS(SELECT 1 FROM project_tracked_issue_work tracked JOIN po_work_items work ON work.child_task_id=tracked.child_task_id AND work.parent_task_id=?
				JOIN tasks child ON child.id=work.child_task_id AND child.status='completed' AND child.project_id=tracked.project_id AND child.owner_id=?
				JOIN accepted_task_reports accepted ON accepted.task_id=child.id
				JOIN jobs report ON report.id=accepted.job_id AND report.task_id=child.id AND report.project_id=child.project_id
					AND report.agent_id=child.owner_id AND report.status='completed' AND COALESCE(report.diagnostic,'')=''
				WHERE tracked.project_id=? AND tracked.source=? AND tracked.issue_id=?)`,
			prior.source, issue.source, issue.id, j.Task, j.Agent, j.Project, issue.source, issue.id).Scan(&eligible); err != nil {
			return nil, err
		}
		if eligible {
			allowed = append(allowed, issue)
		}
	}
	return allowed, nil
}

func (s *Service) enqueueIndependentParentAfterPreapplyFailure(tx *sql.Tx, j job) error {
	prior, err := readIndependentPreapplyFailure(tx, j, "")
	if err != nil || prior.id == "" {
		return err
	}
	scope, current, err := parentOutcomeScopeExcluding(tx, j, prior.id)
	if err != nil || !current || !prior.matches(scope) {
		return err
	}
	events, err := independentOutcomeEvents(tx, j, scope.excludedChild)
	if err != nil {
		return err
	}
	events, err = prior.filterEvents(tx, events)
	if err != nil || len(events) == 0 {
		return err
	}
	issues, _, err := parentOutcomeIssues(tx, j)
	if err != nil {
		return err
	}
	issues, err = prior.filterIssues(tx, j, issues)
	if err != nil {
		return err
	}
	if len(issues) == 0 {
		message := fmt.Sprintf("Verified child outcome %s remains available. No current saved-plan issue and worker pair is outside the unresolved planning scope from job %s.", events[0].id, prior.id)
		return workflowNotice(tx, j.Project, "independent-preapply-wait:"+events[0].id, message)
	}
	source := newID()
	if err := s.enqueueIndependentParentOutcomeEvents(tx, j.Project, j.Task, j.Agent, source, scope, events, issues); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO po_independent_outcome_preapply_wakes VALUES(?,?)`, source, prior.id); err != nil {
		return err
	}
	for _, event := range events {
		if _, err := tx.Exec(`INSERT INTO po_independent_outcome_preapply_events VALUES(?,?)`, event.id, source); err != nil {
			return err
		}
	}
	return nil
}

func independentPreapplyPinsCurrent(tx *sql.Tx, j job, prior independentPreapplyFailure) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_preapply_events WHERE wake_source_id=?)
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_preapply_events pin JOIN po_parent_outcome_events e ON e.job_id=pin.event_job_id
			WHERE pin.wake_source_id=? AND (e.parent_task_id<>? OR e.delivered_source_id IS NOT ? OR EXISTS(
				SELECT 1 FROM po_parent_outcome_events old WHERE old.child_task_id=e.child_task_id AND old.delivered_source_id IN (?,?))
				OR NOT `+independentPreapplyAcceptedEvent+`
				OR NOT EXISTS(SELECT 1 FROM job_timing fresh JOIN job_timing failed ON failed.job_id=? WHERE fresh.job_id=e.job_id AND fresh.settled_at>failed.settled_at)))
		AND NOT EXISTS(SELECT 1 FROM po_parent_outcome_events e WHERE e.delivered_source_id=? AND NOT EXISTS(
			SELECT 1 FROM po_independent_outcome_preapply_events pin WHERE pin.event_job_id=e.job_id AND pin.wake_source_id=?))
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues pin JOIN po_independent_outcome_issues old ON old.source_id=?
			AND old.tracker=pin.tracker AND old.issue_id=pin.issue_id WHERE pin.source_id=?)`,
		j.Source, j.Source, j.Task, j.Source, prior.source, prior.archived, prior.id, j.Source, j.Source, prior.source, j.Source).Scan(&current)
	return current, err
}

func releaseUnusedIndependentPreapplyEvents(tx *sql.Tx, j job) error {
	result, err := tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=NULL WHERE delivered_source_id=? AND parent_task_id=?
		AND EXISTS(SELECT 1 FROM po_independent_outcome_preapply_events pin WHERE pin.event_job_id=po_parent_outcome_events.job_id AND pin.wake_source_id=?)`, j.Source, j.Task, j.Source)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	message := fmt.Sprintf("Independent planning job %s queued no work outside the unresolved scope. Its verified child outcomes remain available (%d). Another attempt requires new evidence.", j.ID, n)
	return workflowNotice(tx, j.Project, "independent-preapply-unused:"+j.ID, message)
}
