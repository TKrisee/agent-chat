package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type parentOutcomeScope struct{ fenced, uncertain, excludedChild, assignment, revision string }

func parentOutcomeScopeFor(tx *sql.Tx, j job) (parentOutcomeScope, bool, error) {
	return parentOutcomeScopeExcluding(tx, j, "")
}

func parentOutcomeScopeExcluding(tx *sql.Tx, j job, preapplyFailure string) (parentOutcomeScope, bool, error) {
	var scope parentOutcomeScope
	err := tx.QueryRow(`SELECT pending.id,old.id,old.task_id,d.assignment_id,d.goal_revision
		FROM direct_root_assignments d JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id
		JOIN jobs pending ON pending.task_id=d.task_id AND pending.project_id=p.id AND pending.agent_id=p.po_id
			AND pending.kind='po_followup' AND pending.status='pending' AND pending.id<>?
		JOIN persistent_workspace_jobs pending_custody ON pending_custody.job_id=pending.id
		JOIN po_parent_outcome_events anchor ON anchor.delivered_source_id=pending.source_id AND anchor.parent_task_id=d.task_id
		JOIN jobs old ON old.id=anchor.job_id AND old.task_id=anchor.child_task_id AND old.status='uncertain'
			AND old.project_id=p.id AND old.agent_id=p.po_id AND old.kind IN ('review','po_followup')
		JOIN persistent_workspace_jobs custody ON custody.job_id=old.id AND custody.project_id=p.id
			AND custody.agent_id=p.po_id AND custody.path=pending_custody.path
		WHERE d.project_id=? AND d.task_id=? AND d.po_id=?
		AND (SELECT count(*) FROM po_parent_outcome_events e WHERE e.delivered_source_id=pending.source_id)=1
		AND NOT EXISTS(SELECT 1 FROM jobs busy WHERE busy.task_id=d.task_id AND busy.id NOT IN (pending.id,?,?)
			AND busy.status IN ('pending','submitted','running','uncertain'))`, j.ID, j.Project, j.Task, j.Agent, j.ID, preapplyFailure).
		Scan(&scope.fenced, &scope.uncertain, &scope.excludedChild, &scope.assignment, &scope.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return scope, false, nil
	}
	if err != nil {
		return scope, false, err
	}
	current, err := projectPlanCurrent(tx, j)
	return scope, current, err
}

func independentOutcomeBound(tx *sql.Tx, source string) (bool, error) {
	var bound bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_wakes WHERE source_id=?)`, source).Scan(&bound)
	return bound, err
}

type independentOutcomeDelivery struct {
	source, job string
	retained    int
}

func originalIndependentOutcomeDelivery(tx *sql.Tx, j job) (independentOutcomeDelivery, error) {
	var delivery independentOutcomeDelivery
	err := tx.QueryRow(`SELECT original.source_id,prior.id,
		(SELECT count(*) FROM po_parent_outcome_events e WHERE e.delivered_source_id=original.source_id AND e.parent_task_id=original.parent_task_id)
		FROM po_independent_outcome_replans r
		JOIN po_independent_outcome_wakes retry ON retry.source_id=r.retry_source_id AND retry.parent_task_id=?
		JOIN jobs current ON current.source_id=retry.source_id AND current.task_id=retry.parent_task_id AND current.id=?
			AND current.project_id=? AND current.agent_id=? AND current.kind='po_followup'
		JOIN po_independent_outcome_wakes original ON original.source_id=r.original_source_id AND original.parent_task_id=retry.parent_task_id
			AND original.assignment_id=retry.assignment_id AND original.fenced_job_id=retry.fenced_job_id
			AND original.uncertain_job_id=retry.uncertain_job_id AND original.goal_revision=retry.goal_revision
		JOIN jobs prior ON prior.source_id=original.source_id AND prior.task_id=original.parent_task_id
			AND prior.project_id=current.project_id AND prior.agent_id=current.agent_id AND prior.kind='po_followup'
			AND prior.status='completed' AND COALESCE(prior.diagnostic,'')=''
		WHERE retry.source_id=?`, j.Task, j.ID, j.Project, j.Agent, j.Source).Scan(&delivery.source, &delivery.job, &delivery.retained)
	if errors.Is(err, sql.ErrNoRows) {
		return delivery, nil
	}
	return delivery, err
}

func linkedIndependentOutcomeNotice(j job, original independentOutcomeDelivery, reason string) string {
	return fmt.Sprintf("Independent parent planning re-offer job %s %s. This one-time re-offer is settled. The original wake job %s keeps its delivered child events (%d). A new eligible child outcome can drive normal planning.", j.ID, reason, original.job, original.retained)
}

// A claim records an attempt before the provider can be called. Absence of an
// invocation timestamp on an existing attempt does not prove no execution.
func settleStaleIndependentParentOutcome(tx *sql.Tx, j job) error {
	original, err := originalIndependentOutcomeDelivery(tx, j)
	if err != nil {
		return err
	}
	if original.job == "" {
		if _, err := tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=NULL
		WHERE delivered_source_id=? AND parent_task_id=? AND EXISTS(
			SELECT 1 FROM po_independent_outcome_wakes w JOIN jobs wake ON wake.source_id=w.source_id AND wake.task_id=w.parent_task_id
			WHERE w.source_id=? AND wake.id=? AND wake.project_id=? AND wake.agent_id=? AND wake.kind='po_followup'
			AND wake.status='pending' AND wake.result IS NULL
			AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=wake.id))`, j.Source, j.Task, j.Source, j.ID, j.Project, j.Agent); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Independent parent outcome authority changed; no new execution started.'
		WHERE id=? AND status='pending'`, j.ID); err != nil {
		return err
	}
	if original.job != "" {
		message := linkedIndependentOutcomeNotice(j, original, "lost its current authority before launch")
		return workflowNotice(tx, j.Project, "independent-outcome-stale:"+j.ID, message)
	}
	var retained int
	if err := tx.QueryRow(`SELECT count(*) FROM po_parent_outcome_events e JOIN po_independent_outcome_wakes w ON w.source_id=e.delivered_source_id
		WHERE w.source_id=? AND w.parent_task_id=? AND e.parent_task_id=w.parent_task_id`, j.Source, j.Task).Scan(&retained); err != nil || retained == 0 {
		return err
	}
	message := fmt.Sprintf("Independent parent planning job %s lost its current authority before a new launch. Its %d delivered child events remain reserved because no-start proof for the earlier attempt is unavailable.", j.ID, retained)
	return workflowNotice(tx, j.Project, "independent-outcome-stale:"+j.ID, message)
}

// The caller reached a local storage failure before Execute or the first launch
// callback in this attempt. An earlier attempt cannot be ruled out by timing.
func settleIndependentOutcomeStorageFailure(tx *sql.Tx, j job, atGate bool) (bool, error) {
	if j.Kind != "po_followup" || !j.Request.IndependentParentOutcome {
		return false, nil
	}
	var firstLocalAttempt bool
	err := tx.QueryRow(`SELECT (SELECT count(*)=1 AND (? OR count(a.invoked_at)=0) AND count(a.returned_at)=0 FROM job_attempt_timing a WHERE a.job_id=wake.id)
			FROM po_independent_outcome_wakes w JOIN jobs wake ON wake.source_id=w.source_id AND wake.task_id=w.parent_task_id
			WHERE wake.id=? AND wake.source_id=? AND wake.task_id=? AND wake.project_id=? AND wake.agent_id=?
			AND wake.kind='po_followup' AND wake.status='submitted' AND wake.result IS NULL`, atGate, j.ID, j.Source, j.Task, j.Project, j.Agent).Scan(&firstLocalAttempt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	original, err := originalIndependentOutcomeDelivery(tx, j)
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?`, j.ID); err != nil {
		return false, err
	}
	stage := "clean workspace preparation"
	if atGate {
		stage = "clean workspace verification at the start gate"
	}
	message := fmt.Sprintf("Independent parent planning job %s failed %s before native launch. Prior delivery evidence remains reserved.", j.ID, stage)
	if original.job != "" {
		message = linkedIndependentOutcomeNotice(j, original, "failed "+stage+" before native launch")
	} else if firstLocalAttempt {
		if _, err = tx.Exec(`INSERT INTO po_independent_outcome_storage_failures(event_job_id,wake_source_id)
				SELECT job_id,? FROM po_parent_outcome_events WHERE delivered_source_id=? AND parent_task_id=? ON CONFLICT(event_job_id) DO NOTHING`, j.Source, j.Source, j.Task); err != nil {
			return false, err
		}
		released, err := tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=NULL WHERE delivered_source_id=? AND parent_task_id=?`, j.Source, j.Task)
		if err != nil {
			return false, err
		}
		n, err := released.RowsAffected()
		if err != nil {
			return false, err
		}
		message = fmt.Sprintf("Independent parent planning job %s failed %s before native launch. Its %d child events returned to normal reconciliation. The isolated wake will not retry those events automatically.", j.ID, stage, n)
	}
	diagnostic := "Independent parent planning did not start because " + stage + " failed."
	if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=?`, diagnostic, j.ID); err != nil {
		return false, err
	}
	return true, workflowNotice(tx, j.Project, "independent-outcome-storage:"+j.ID, message)
}

func (s *Service) validIndependentParentOutcome(tx *sql.Tx, j job) (bound, current bool, err error) {
	bound, err = independentOutcomeBound(tx, j.Source)
	if err != nil || (!bound && !j.Request.IndependentParentOutcome) {
		return bound, false, err
	}
	if !bound || !j.Request.IndependentParentOutcome || j.Kind != "po_followup" || j.Project == "" || j.Task == "" || j.Request.Kind != j.Kind || j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project || j.Request.TaskID != j.Task || j.Request.Role != "po" {
		return true, false, nil
	}
	var failedID string
	if err = tx.QueryRow(`SELECT failed_job_id FROM po_independent_outcome_preapply_wakes WHERE source_id=?`, j.Source).Scan(&failedID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, false, err
	}
	var prior independentPreapplyFailure
	if failedID != "" {
		prior, err = readIndependentPreapplyFailure(tx, j, failedID)
		if err != nil || prior.id != failedID {
			return true, false, err
		}
	}
	scope, ok, err := parentOutcomeScopeExcluding(tx, j, prior.id)
	if err != nil || !ok {
		return true, false, err
	}
	if prior.id != "" {
		if !prior.matches(scope) {
			return true, false, nil
		}
		current, err := independentPreapplyPinsCurrent(tx, j, prior)
		if err != nil || !current {
			return true, false, err
		}
	}
	original, err := originalIndependentOutcomeDelivery(tx, j)
	if err != nil {
		return true, false, err
	}
	eventSource := j.Source
	if original.job != "" {
		eventSource = original.source
		events, err := independentOutcomeEventsForDelivery(tx, j, scope.excludedChild, eventSource)
		if err != nil || original.retained == 0 || len(events) != original.retained {
			return true, false, err
		}
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_wakes w
		JOIN clean_workspace_jobs clean ON clean.job_id=? AND clean.project_id=? AND clean.agent_id=? AND clean.path=? AND clean.blocked=0
		JOIN persistent_workspace_jobs old ON old.job_id=w.uncertain_job_id AND old.path<>clean.path
		WHERE w.source_id=? AND w.parent_task_id=? AND w.fenced_job_id=? AND w.uncertain_job_id=? AND w.assignment_id=? AND w.goal_revision=?
		AND EXISTS(SELECT 1 FROM po_parent_outcome_events e WHERE e.delivered_source_id=? AND e.parent_task_id=w.parent_task_id AND e.child_task_id<>?)
		AND NOT EXISTS(SELECT 1 FROM po_parent_outcome_events e JOIN jobs unsettled ON unsettled.task_id=e.child_task_id AND unsettled.status='uncertain' WHERE e.delivered_source_id=?))`,
		j.ID, j.Project, j.Agent, j.Request.Workspace, j.Source, j.Task, scope.fenced, scope.uncertain, scope.assignment, scope.revision, eventSource, scope.excludedChild, eventSource).Scan(&current)
	if err != nil || !current {
		return true, false, err
	}
	context, err := parentOutcomeContext(tx, j.Agent, j.Project, j.Task, j.Source)
	if err != nil || len(context) != 2 || len(context) != len(j.Request.Context) {
		return true, false, err
	}
	for i, message := range context {
		saved := j.Request.Context[i]
		if message.ID != saved.ID || message.Sender != saved.Sender || message.Role != saved.Role || message.Text != saved.Text || len(saved.Attachments) != 0 {
			return true, false, nil
		}
	}
	return true, true, nil
}

func parentOutcomeContext(tx *sql.Tx, po, project, parent, source string) ([]runtimeapi.Message, error) {
	return querySlice(tx, `SELECT m.id,m.sender,m.role,m.text FROM po_independent_outcome_wakes w JOIN messages m ON m.id IN (w.assignment_id,w.source_id)
		WHERE w.source_id=? AND w.parent_task_id=? AND m.task_id=? AND m.project_id=? AND m.recipient=?
		AND ((m.id=w.assignment_id AND m.sender='root' AND m.role='root') OR (m.id=w.source_id AND m.sender='service' AND m.role='system')) ORDER BY m.seq`,
		func(rows *sql.Rows) (runtimeapi.Message, error) {
			var m runtimeapi.Message
			err := rows.Scan(&m.ID, &m.Sender, &m.Role, &m.Text)
			return m, err
		}, source, parent, parent, project, po)
}

type independentOutcomeEvent struct{ id, task, title, status, detail string }

func (s *Service) reconcileIndependentParentOutcomes(tx *sql.Tx) error {
	type parent struct{ project, task, po string }
	parents, err := querySlice(tx, `SELECT DISTINCT t.project_id,t.id,t.owner_id FROM po_parent_outcome_events e
		JOIN tasks t ON t.id=e.parent_task_id AND t.status='assigned' JOIN projects p ON p.id=t.project_id AND p.stopped=0 AND p.po_id=t.owner_id
		WHERE e.delivered_source_id IS NULL`, func(rows *sql.Rows) (parent, error) {
		var p parent
		err := rows.Scan(&p.project, &p.task, &p.po)
		return p, err
	})
	if err != nil {
		return err
	}
	for _, parent := range parents {
		if err = s.enqueueIndependentParentOutcome(tx, parent.project, parent.task, parent.po); err != nil {
			return err
		}
	}
	return nil
}

func independentOutcomeEvents(tx *sql.Tx, j job, excluded string) ([]independentOutcomeEvent, error) {
	return independentOutcomeEventsForDelivery(tx, j, excluded, "")
}

func independentOutcomeEventsForDelivery(tx *sql.Tx, j job, excluded, delivery string) ([]independentOutcomeEvent, error) {
	return querySlice(tx, `SELECT e.job_id,c.id,c.title,c.status,COALESCE(assessment.text,report.text,held.text,o.diagnostic,'')
		FROM po_parent_outcome_events e JOIN tasks c ON c.id=e.child_task_id AND c.project_id=? AND c.owner_id=?
		JOIN jobs o ON o.id=e.job_id AND o.task_id=c.id AND o.agent_id=? AND o.project_id=c.project_id AND o.status='completed'
		LEFT JOIN task_holds hold ON hold.task_id=c.id AND hold.status='active' AND hold.po_id=c.owner_id AND hold.project_id=c.project_id
		LEFT JOIN local_hold_investigations inv ON inv.source_id=o.source_id AND inv.hold_job_id=hold.job_id AND o.kind='po_hold_investigation'
		LEFT JOIN messages assessment ON assessment.id=inv.assessment_id AND assessment.task_id=c.id AND assessment.project_id=c.project_id
			AND assessment.sender=c.owner_id AND assessment.recipient=c.owner_id AND assessment.role='po'
		LEFT JOIN messages held ON held.id=hold.root_message_id AND held.task_id=c.id AND held.project_id=c.project_id AND held.sender=c.owner_id AND held.recipient='root' AND held.role='po'
		LEFT JOIN accepted_task_reports r ON r.task_id=c.id
		LEFT JOIN messages report ON report.id=r.message_id AND report.task_id=c.id AND report.project_id=c.project_id AND report.sender=c.owner_id AND report.role='po'
		WHERE e.parent_task_id=? AND COALESCE(e.delivered_source_id,'')=? AND c.id<>?
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_storage_failures failed WHERE failed.event_job_id=e.job_id)
		AND ((c.status='completed' AND report.id IS NOT NULL) OR (c.status='blocked' AND ((hold.job_id=o.id AND COALESCE(o.diagnostic,'')='') OR assessment.id IS NOT NULL OR o.diagnostic LIKE 'invalid runtime result:%')))
		AND NOT EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=c.id AND old.status='uncertain')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='job' AND retired.id=o.id) OR (retired.kind='task' AND retired.id=c.id))
		ORDER BY e.rowid DESC LIMIT 64`, func(rows *sql.Rows) (independentOutcomeEvent, error) {
		var e independentOutcomeEvent
		err := rows.Scan(&e.id, &e.task, &e.title, &e.status, &e.detail)
		return e, err
	}, j.Project, j.Agent, j.Agent, j.Task, delivery, excluded)
}

func (s *Service) enqueueIndependentParentOutcome(tx *sql.Tx, project, parent, poID string) error {
	j := job{Project: project, Task: parent, Agent: poID}
	scope, ok, err := parentOutcomeScopeFor(tx, j)
	if err != nil {
		return err
	}
	if !ok {
		return s.enqueueIndependentParentAfterPreapplyFailure(tx, j)
	}
	events, err := independentOutcomeEvents(tx, j, scope.excludedChild)
	if err != nil || len(events) == 0 {
		return err
	}
	issues, _, err := parentOutcomeIssues(tx, j)
	if err != nil {
		return err
	}
	return s.enqueueIndependentParentOutcomeEvents(tx, project, parent, poID, newID(), scope, events, issues)
}

func (s *Service) enqueueIndependentParentOutcomeEvents(tx *sql.Tx, project, parent, poID, source string, scope parentOutcomeScope, events []independentOutcomeEvent, issues []parentOutcomeIssue) error {
	po, err := getAgent(tx, poID)
	if err != nil {
		return err
	}
	var summary strings.Builder
	summary.WriteString("New verified child outcomes for this assignment. The unresolved child and its pending follow-up remain fenced. Existing holds and approval requirements remain in effect.\n")
	seen := map[string]bool{}
	for _, e := range events {
		if seen[e.task] {
			continue
		}
		seen[e.task] = true
		fmt.Fprintf(&summary, "- %s [%s]: %s\n", outcomeText(e.title, 240), e.status, outcomeText(e.detail, 600))
	}
	summary.WriteString("\nAuthorized saved issue and worker pairs for necessary independent work (source / issue ID / worker ID / planned title):\n")
	for _, issue := range issues {
		fmt.Fprintf(&summary, "- %s / %s / %s / %s\n", issue.source, issue.id, issue.worker, outcomeText(issue.title, 240))
	}
	if len(issues) == 0 {
		summary.WriteString("No independently eligible tracker issue is proven. Report concrete unmet prerequisites without proposing work.\n")
	}
	workers, err := querySlice(tx, `SELECT name,id FROM agents a WHERE project_id=? AND role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id) ORDER BY name,id LIMIT 64`,
		func(row *sql.Rows) (string, error) {
			var name, id string
			err := row.Scan(&name, &id)
			return outcomeText(name, 80) + " / " + id, err
		}, project)
	if err != nil {
		return err
	}
	summary.WriteString("\nRegistered worker names and IDs:\n" + strings.Join(workers, "\n"))
	type prerequisites struct{ blocked, waiting int }
	var deps prerequisites
	if err = tx.QueryRow(`SELECT count(*) FILTER (WHERE r.reason LIKE 'Required work is blocked:%'),count(*) FILTER (WHERE r.reason LIKE 'Awaiting required work:%')
		FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id WHERE p.parent_task_id=? AND p.project_id=? AND r.status='pending' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)`, parent, project).
		Scan(&deps.blocked, &deps.waiting); err != nil {
		return err
	}
	if deps.blocked+deps.waiting > 0 {
		fmt.Fprintf(&summary, "\nSaved work remains queued behind dependencies: %d rows with a blocked prerequisite and %d awaiting a prerequisite. Keep their existing roles and dependency gates.\n", deps.blocked, deps.waiting)
	}
	if err = addMessage(tx, source, "service", poID, "system", summary.String(), project, parent); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_independent_outcome_wakes VALUES(?,?,?,?,?,?)`, source, parent, scope.assignment, scope.fenced, scope.uncertain, scope.revision); err != nil {
		return err
	}
	for _, issue := range issues {
		if _, err = tx.Exec(`INSERT INTO po_independent_outcome_issues VALUES(?,?,?,?)`, source, issue.source, issue.id, issue.worker); err != nil {
			return err
		}
	}
	for _, e := range events {
		if _, err = tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=? WHERE job_id=? AND delivered_source_id IS NULL`, source, e.id); err != nil {
			return err
		}
	}
	if err = s.enqueue(tx, po, project, parent, source, "po_followup", "Coordinate only these independent outcomes. Propose necessary new work only for listed exact tracker issue identities, using an existing worker ID and a distinct work role. Do not reassign, revisit or unblock held or uncertain work. Report progress to Root, including any prerequisite preventing additional work."); err != nil {
		return err
	}
	return s.isolateIndependentParentOutcome(tx, source)
}

func outcomeText(text string, limit int) string {
	text = strings.ToValidUTF8(text, "�")
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

func (s *Service) isolateIndependentParentOutcome(tx *sql.Tx, source string) error {
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE source_id=? AND kind='po_followup' AND status='pending'`, source))
	if err != nil {
		return err
	}
	if err = raw.decodeRequest(); err != nil {
		return err
	}
	var root string
	if err = tx.QueryRow(`SELECT path FROM persistent_project_workspaces WHERE project_id=?`, raw.Project).Scan(&root); err != nil {
		return err
	}
	req := raw.Request
	req.Workspace = filepath.Join(root, "clean", raw.ID)
	req.IndependentParentOutcome = true
	req.ModelSelection, req.InitialProjectPlan, req.ReferenceSelection = false, false, false
	req.ReplanPlanRows = nil
	req.DeltaPlanning = false
	req.CurrentPlanRows = nil
	req.CurrentPlanTruncated = false
	req.ArtifactRecovery, req.POCoordination, req.CleanWorkspaceSelection = false, false, false
	req.TechnicalHoldSelection, req.AllowTechnicalHoldResolution = false, false
	req.Instructions = "Coordinate only the listed independent child outcomes and authorized tracker issue identities. Report actual next work and unresolved prerequisites to Root. Use an exact worker ID and a distinct role only for necessary independent work. Do not use attachments, reuse a workspace, clear a hold, repeat prior work, or request approval in this turn."
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM po_coordination_goal_snapshots WHERE job_id=?`, raw.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, raw.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, raw.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`, raw.ID, raw.Project, raw.Agent, req.Workspace, "pending:"+newID()); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, payload, raw.ID)
	return err
}

type parentOutcomeIssue struct{ source, id, title, worker string }

func parentOutcomeIssues(tx *sql.Tx, j job) ([]parentOutcomeIssue, map[trackedIssueRole]bool, error) {
	var unmapped bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items item JOIN jobs old ON old.task_id=item.child_task_id AND old.status='uncertain'
		WHERE item.parent_task_id=? AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work t WHERE t.project_id=? AND t.child_task_id=old.task_id))`, j.Task, j.Project).Scan(&unmapped); err != nil || unmapped {
		return nil, nil, err
	}
	jobs, err := querySlice(tx, `SELECT j.id,j.source_id,j.result FROM po_assignment_plans p JOIN jobs j ON j.id=p.job_id AND j.task_id=p.parent_task_id AND j.project_id=p.project_id
		WHERE p.parent_task_id=? AND p.project_id=? AND j.agent_id=? AND j.status='completed' AND `+admittedPlanDiagnostic+`
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id) ORDER BY j.rowid`,
		func(row *sql.Rows) (struct {
			id, source string
			result     []byte
		}, error) {
			var p struct {
				id, source string
				result     []byte
			}
			err := row.Scan(&p.id, &p.source, &p.result)
			return p, err
		}, j.Task, j.Project, j.Agent)
	if err != nil {
		return nil, nil, err
	}
	type index struct {
		key, hash, status, child string
		position                 int
	}
	seen := map[[3]string]bool{}
	roles := map[trackedIssueRole]bool{}
	var issues []parentOutcomeIssue
	for _, plan := range jobs {
		if err := requireCurrentProjectSource(tx, j.Project, plan.source); errors.Is(err, errWorkflow) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		result, err := decodePersistedResult(plan.result)
		if err != nil {
			return nil, nil, err
		}
		rows, err := querySlice(tx, `SELECT item_key,action_sha256,status,COALESCE(child_task_id,''),source_index FROM po_assignment_plan_rows r WHERE plan_job_id=? AND item_key<>'' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256) ORDER BY ordinal`, func(row *sql.Rows) (index, error) {
			var i index
			err := row.Scan(&i.key, &i.hash, &i.status, &i.child, &i.position)
			return i, err
		}, plan.id)
		if err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			if row.position < 0 || row.position >= len(result.Actions) {
				continue
			}
			a := result.Actions[row.position]
			if a.Type != "queue_work_item" || a.PlanKey != row.key || !issueSourcePattern.MatchString(a.ExternalIssueSource) || !issueIDPattern.MatchString(a.ExternalIssueID) || !issueRolePattern.MatchString(a.ExternalIssueRole) {
				continue
			}
			fingerprint, err := planActionFingerprint(a)
			if err != nil {
				return nil, nil, err
			}
			if fingerprint != row.hash {
				continue
			}
			roles[issueRoleFor(a)] = true
			if row.status == "blocked" || len(issues) == 64 {
				continue
			}
			worker, err := parentOutcomeIssueWorker(tx, j, a, row.child)
			if err != nil {
				return nil, nil, err
			}
			key := [3]string{a.ExternalIssueSource, a.ExternalIssueID, worker}
			if worker == "" || seen[key] {
				continue
			}
			seen[key] = true
			eligible, err := independentIssueAvailable(tx, j.Project, key[0], key[1])
			if err != nil {
				return nil, nil, err
			}
			if eligible {
				issues = append(issues, parentOutcomeIssue{source: key[0], id: key[1], title: a.Title, worker: worker})
			}
		}
	}
	return issues, roles, nil
}

func parentOutcomeIssueWorker(tx *sql.Tx, j job, action runtimeapi.Action, child string) (string, error) {
	if child == "" {
		// Unadmitted rows retain the original recipient, which can be an exact
		// worker name. Resolve it like normal admission and pin only the ID.
		return resolveProjectWorkItemWorker(tx, j.Project, action.Recipient)
	}
	var worker string
	err := tx.QueryRow(`SELECT id FROM agents a WHERE a.project_id=? AND a.role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
		AND EXISTS(SELECT 1 FROM project_tracked_issue_work tracked JOIN po_work_items item ON item.child_task_id=tracked.child_task_id
			JOIN jobs w ON w.task_id=tracked.child_task_id AND w.agent_id=a.id AND w.project_id=a.project_id AND w.kind='work'
			JOIN messages input ON input.id=w.source_id AND input.project_id=w.project_id AND input.task_id=w.task_id
				AND input.sender=? AND input.recipient=a.id AND input.role='po'
			WHERE tracked.project_id=a.project_id AND tracked.source=? AND tracked.issue_id=? AND tracked.work_role=? AND tracked.child_task_id=?
				AND item.parent_task_id=? AND (a.id=? OR a.name=?)
				AND NOT EXISTS(SELECT 1 FROM jobs newer WHERE newer.task_id=w.task_id AND newer.kind='work' AND newer.rowid>w.rowid))`,
		j.Project, j.Agent, action.ExternalIssueSource, action.ExternalIssueID, action.ExternalIssueRole, child, j.Task, action.Recipient, action.Recipient).Scan(&worker)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return worker, err
}

func independentIssueAvailable(tx *sql.Tx, project, source, id string) (bool, error) {
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_tracked_issues issue WHERE issue.project_id=? AND issue.source=? AND issue.issue_id=?
		AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work role JOIN tasks child ON child.id=role.child_task_id
			WHERE role.project_id=issue.project_id AND role.source=issue.source AND role.issue_id=issue.issue_id
			AND (child.status='blocked' OR EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=child.id AND old.status='uncertain')
			OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=child.id AND h.status='active')
			OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=child.id AND a.status='pending'))))`, project, source, id).Scan(&eligible)
	return eligible, err
}

func independentOutcomeFields(action runtimeapi.Action) bool {
	return action.Task == "" && action.ReplyTo == "" && action.Model == "" && action.Provider == "" && action.Effort == "" &&
		action.Category == "" && action.ModelReason == "" && action.ReuseWorkspaceJob == "" && !action.CleanWorkspace &&
		action.PlanKey == "" && action.PlanBlockedReason == "" && action.BacklogIssueID == "" && action.BacklogIssueRevision == "" &&
		action.BacklogDisposition == "" && len(action.DependsOn) == 0 && len(action.ReferenceIDs) == 0
}

func validIndependentOutcomeIssueMetadata(issue trackedIssueRole) bool {
	return issueSourcePattern.MatchString(issue.source) && issueIDPattern.MatchString(issue.issue) && issueRolePattern.MatchString(issue.role)
}

func (s *Service) applyIndependentParentOutcome(tx *sql.Tx, j job, po agent, result runtimeapi.Result, files []attachmentData) error {
	if len(files) != 0 || len(result.Attachments) != 0 || len(result.Text) > 128*1024 {
		return fmt.Errorf("%w: independent outcomes cannot send attachments or oversized text", errWorkflow)
	}
	for _, action := range result.Actions {
		if action.Type != "report_progress" && action.Type != "queue_work_item" {
			return fmt.Errorf("%w: independent outcome permits only scoped work and progress", errWorkflow)
		}
	}
	issues, roles, err := parentOutcomeIssues(tx, j)
	if err != nil {
		return err
	}
	queued := false
	for index, action := range result.Actions {
		if _, err := tx.Exec(`SAVEPOINT independent_outcome_item`); err != nil {
			return err
		}
		var actionErr error
		issue := issueRoleFor(action)
		if action.Type == "report_progress" && independentOutcomeFields(action) && (issue == (trackedIssueRole{}) || validIndependentOutcomeIssueMetadata(issue)) {
			// A progress note's tracker metadata is retained with the typed
			// result. It conveys no issue, worker, or routing authority.
			actionErr = s.reportPOProgress(tx, j, po, action, false, false)
		} else if action.Type == "queue_work_item" {
			actionErr = s.queueIndependentOutcomeWork(tx, j, po, action, issues, roles)
		} else {
			actionErr = workItemPlanning("progress includes fields outside its scope")
		}
		if actionErr != nil {
			if !errors.Is(actionErr, errWorkflow) {
				return actionErr
			}
			if _, err = tx.Exec(`ROLLBACK TO independent_outcome_item`); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(`RELEASE independent_outcome_item`); err != nil {
			return err
		}
		if action.Type == "queue_work_item" || actionErr != nil {
			status, reason := "queued", ""
			if actionErr != nil {
				status, reason = "rejected", actionErr.Error()
			}
			queued = queued || status == "queued"
			if _, err = tx.Exec(`INSERT INTO po_independent_outcome_proposals VALUES(?,?,?,?)`, j.ID, index, status, reason); err != nil {
				return err
			}
		}
	}
	if !queued {
		return releaseUnusedIndependentPreapplyEvents(tx, j)
	}
	return nil
}

func (s *Service) queueIndependentOutcomeWork(tx *sql.Tx, j job, po agent, action runtimeapi.Action, issues []parentOutcomeIssue, roles map[trackedIssueRole]bool) error {
	issue := issueRoleFor(action)
	if !independentOutcomeFields(action) || planRowShapeReason(j.Project, action) != "" || action.Project != j.Project || !validIndependentOutcomeIssueMetadata(issue) {
		return workItemPlanning("work proposal requires an exact scoped tracker issue, distinct role, and ordinary worker brief")
	}
	if !parentOutcomePair(issues, issue.source, issue.issue, action.Recipient) {
		return workItemPlanning("tracker issue is unavailable or intersects unresolved work")
	}
	if roles[issue] {
		return workItemPlanning("this exact issue role already belongs to a saved plan and must follow its existing dependencies")
	}
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_issues pin JOIN agents worker ON worker.id=pin.worker_id AND worker.id=? AND worker.project_id=? AND worker.role='worker'
		WHERE pin.source_id=? AND pin.tracker=? AND pin.issue_id=?
		AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work role WHERE role.project_id=worker.project_id AND role.source=pin.tracker AND role.issue_id=pin.issue_id AND role.work_role=? COLLATE NOCASE))`,
		action.Recipient, j.Project, j.Source, issue.source, issue.issue, issue.role).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return workItemPlanning("worker or proposed role does not identify independent work in the pinned tracker issues")
	}
	child := newID()
	if err = s.queuePOWorkItem(tx, j, po, action, plannedWorkItem{child: child}); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO project_tracked_issue_work(project_id,source,issue_id,work_role,child_task_id) VALUES(?,?,?,?,?)`, j.Project, issue.source, issue.issue, issue.role, child); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO po_independent_outcome_children(job_id,source_id,tracker,issue_id,work_role)
		SELECT id,?,?,?,? FROM jobs WHERE kind='work' AND task_id=? AND project_id=? AND agent_id=?`, j.Source, issue.source, issue.issue, issue.role, child, j.Project, action.Recipient)
	return err
}

func parentOutcomePair(issues []parentOutcomeIssue, source, id, worker string) bool {
	for _, issue := range issues {
		if issue.source == source && issue.id == id && issue.worker == worker {
			return true
		}
	}
	return false
}

func independentOutcomeChildCurrent(tx *sql.Tx, j job) (bound, current bool, err error) {
	var project, parent, po, tracker, issue, role, source, revision string
	err = tx.QueryRow(`SELECT outcome.project_id,w.parent_task_id,outcome.agent_id,c.tracker,c.issue_id,c.work_role,c.source_id,w.goal_revision
		FROM po_independent_outcome_children c JOIN po_independent_outcome_wakes w ON w.source_id=c.source_id
		JOIN jobs outcome ON outcome.source_id=w.source_id AND outcome.task_id=w.parent_task_id
		WHERE c.job_id=? AND outcome.status='completed' AND COALESCE(outcome.diagnostic,'')=''`, j.ID).
		Scan(&project, &parent, &po, &tracker, &issue, &role, &source, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_children WHERE job_id=?)`, j.ID).Scan(&bound)
		return bound, false, err
	}
	if err != nil || project != j.Project || j.Kind != "work" {
		return true, false, err
	}
	parentCurrent, err := projectPlanCurrent(tx, job{Project: project, Task: parent, Agent: po})
	if err != nil || !parentCurrent {
		return true, false, err
	}
	var exact bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_issues pin
		JOIN project_tracked_issue_work tracked ON tracked.project_id=? AND tracked.source=pin.tracker AND tracked.issue_id=pin.issue_id
			AND tracked.work_role=? AND tracked.child_task_id=?
		JOIN po_work_items item ON item.child_task_id=tracked.child_task_id AND item.parent_task_id=?
		JOIN direct_root_assignments d ON d.task_id=item.parent_task_id AND d.goal_revision=?
		WHERE pin.source_id=? AND pin.tracker=? AND pin.issue_id=? AND pin.worker_id=?)`, project, role, j.Task, parent, revision, source, tracker, issue, j.Agent).Scan(&exact)
	if err != nil || !exact {
		return true, false, err
	}
	issues, _, err := parentOutcomeIssues(tx, job{Project: project, Task: parent, Agent: po})
	return true, parentOutcomePair(issues, tracker, issue, j.Agent), err
}
