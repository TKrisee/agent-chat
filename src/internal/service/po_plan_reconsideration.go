package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"agentchat/src/internal/runtimeapi"
)

// Reconsideration can move unadmitted work, never clear a hold or replay a job.
// The alias "prior" denotes the earlier Root-assigned parent.
const replanParentOpen = `prior.status IN ('assigned','blocked')
	AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=prior.id AND h.status='active')
	AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=prior.id AND a.status IN ('pending','denied'))
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=prior.id)`

// A supersession is only effective after the exact successor's accepted review
// has committed. The archived work row itself remains unchanged.
const acceptedPlanSupersessions = `SELECT x.prior_plan_id,x.prior_ordinal,earlier.parent_task_id AS prior_parent_id,
	newer.parent_task_id AS successor_parent_id,x.child_task_id
	FROM po_plan_supersessions x JOIN po_assignment_plans earlier ON earlier.job_id=x.prior_plan_id
	JOIN po_assignment_plans newer ON newer.job_id=x.plan_id AND newer.project_id=earlier.project_id
	JOIN po_assignment_plan_rows next ON next.plan_job_id=x.plan_id AND next.ordinal=x.ordinal AND next.child_task_id=x.child_task_id AND next.status='applied'
	JOIN po_work_items item ON item.child_task_id=x.child_task_id AND item.parent_task_id=newer.parent_task_id
	JOIN projects p ON p.id=earlier.project_id
	JOIN tasks prior ON prior.id=earlier.parent_task_id AND prior.project_id=p.id AND prior.owner_id=p.po_id
	JOIN tasks child ON child.id=x.child_task_id AND child.project_id=p.id AND child.owner_id=p.po_id AND child.status='completed'
	JOIN accepted_task_reports accepted ON accepted.task_id=child.id
	JOIN jobs review ON review.id=accepted.job_id AND review.task_id=child.id AND review.project_id=p.id AND review.agent_id=p.po_id
		AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
	JOIN messages report ON report.id=accepted.message_id AND report.task_id=child.id AND report.project_id=p.id
		AND report.sender=p.po_id AND report.recipient=p.po_id AND report.role='po' AND report.room_id='dm:'||p.po_id||':'||p.po_id
	WHERE NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (prior.id,child.id,newer.parent_task_id))
		OR (r.kind='job' AND r.id IN (review.id,earlier.job_id,newer.job_id)) OR (r.kind='agent' AND r.id=p.po_id))`

const effectivePlanDependency = `SELECT CASE WHEN replacement.child_task_id IS NOT NULL THEN 'applied' ELSE r.status END,
	COALESCE(replacement.child_task_id,r.child_task_id,''),
	CASE WHEN replacement.child_task_id IS NOT NULL THEN 'completed' ELSE COALESCE(child.status,'') END
	FROM po_assignment_plan_rows r LEFT JOIN tasks child ON child.id=r.child_task_id
	LEFT JOIN (` + acceptedPlanSupersessions + `) replacement ON replacement.prior_plan_id=r.plan_job_id AND replacement.prior_ordinal=r.ordinal
	WHERE r.plan_job_id=? AND r.item_key=?`

const incompletePlanRow = `(r.status<>'applied' OR COALESCE(child.status,'')<>'completed')
	AND NOT EXISTS(SELECT 1 FROM (` + acceptedPlanSupersessions + `) replacement WHERE replacement.prior_plan_id=r.plan_job_id AND replacement.prior_ordinal=r.ordinal)
	AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)`

const currentReplanParentWake = `NOT EXISTS(SELECT 1 FROM po_replan_parent_wakes wake WHERE wake.source_id=j.source_id AND NOT EXISTS(
	SELECT 1 FROM tasks prior JOIN direct_root_assignments d ON d.task_id=prior.id AND d.project_id=prior.project_id AND d.po_id=prior.owner_id
	JOIN projects p ON p.id=prior.project_id AND p.po_id=prior.owner_id AND p.stopped=0
	WHERE prior.id=wake.prior_task_id AND prior.id=j.task_id AND p.id=j.project_id AND p.po_id=j.agent_id AND prior.status='assigned'
	AND ` + replanParentOpen + `
	AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
	AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
	AND NOT EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=prior.id AND old.id<>j.id AND old.status='uncertain')
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id=p.po_id) OR (r.kind='job' AND r.id=d.root_job_id))))`

// The durable authority of a reconsidered parent wake. Unlike the current-wake
// predicate it ignores conditions the scheduler waits out (a stop, a hold, a
// pending approval, an unsettled sibling job or a held parent), so it fails
// only when the wake can never become current again: its parent, PO or Root
// assignment changed or retired, the project goal changed, the parent closed,
// or an operator denied its approval.
const staleReplanParentWake = `EXISTS(SELECT 1 FROM po_replan_parent_wakes wake WHERE wake.source_id=j.source_id AND NOT EXISTS(
	SELECT 1 FROM tasks prior JOIN direct_root_assignments d ON d.task_id=prior.id AND d.project_id=prior.project_id AND d.po_id=prior.owner_id
	JOIN projects p ON p.id=prior.project_id AND p.po_id=prior.owner_id
	WHERE prior.id=wake.prior_task_id AND prior.id=j.task_id AND p.id=j.project_id AND p.po_id=j.agent_id AND prior.status IN ('assigned','blocked')
	AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=prior.id AND a.status='denied')
	AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
	AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=prior.id) OR (r.kind='agent' AND r.id=p.po_id) OR (r.kind='job' AND r.id=d.root_job_id))))`

const staleReplanParentWakeDiagnostic = "Reconsidered parent authority changed before launch; no action was taken."

// A wake withheld at its start gate returns to pending, where the claim
// predicate no longer selects it. Settle each pending wake whose authority is
// gone so it cannot hold its parent or a team reset open. Nothing is applied
// or replayed: its reserved outcomes, archived plan rows and supersessions stay
// recorded, and the wake marker keeps reconciliation from queueing another.
func settleStaleReplanParentWakes(tx *sql.Tx) error {
	type staleWake struct{ id, project, task string }
	wakes, err := querySlice(tx, `SELECT j.id,j.project_id,j.task_id FROM jobs j WHERE j.kind='po_followup' AND j.status='pending'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id) AND `+staleReplanParentWake+` ORDER BY j.rowid`,
		func(rows *sql.Rows) (staleWake, error) {
			var w staleWake
			err := rows.Scan(&w.id, &w.project, &w.task)
			return w, err
		})
	if err != nil {
		return err
	}
	for _, w := range wakes {
		res, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status='pending'`, staleReplanParentWakeDiagnostic, w.id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			continue
		}
		message := fmt.Sprintf("The report turn %s for reconsidered assignment %s was not started because the assignment's authority changed. Its recorded outcomes are unchanged and it will not be retried automatically; continue the assignment under current authority if it still needs a report.", w.id, w.task)
		if err = workflowNotice(tx, w.project, "replan-wake-stale:"+w.id, message); err != nil {
			return err
		}
	}
	return nil
}

func replanParentWakeCurrent(tx *sql.Tx, j job) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT `+currentReplanParentWake+` FROM (SELECT ? AS id,? AS source_id,? AS task_id,? AS project_id,? AS agent_id) j`,
		j.ID, j.Source, j.Task, j.Project, j.Agent).Scan(&current)
	return current, err
}

func (s *Service) reconcileSupersededParentReports(tx *sql.Tx, project string) error {
	jobs, err := querySlice(tx, `WITH replacement AS (`+acceptedPlanSupersessions+`)
		SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.status,j.request
		FROM direct_root_assignments d JOIN tasks prior ON prior.id=d.task_id AND prior.status='assigned'
		JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
		JOIN jobs j ON j.task_id=prior.id AND j.agent_id=p.po_id AND j.project_id=p.id AND j.source_id=d.assignment_id AND j.kind='assignment' AND j.status='completed'
		WHERE (?='' OR p.id=?) AND `+replanParentOpen+`
		AND EXISTS(SELECT 1 FROM replacement a WHERE a.prior_parent_id=prior.id AND a.successor_parent_id<>prior.id)
		AND NOT EXISTS(SELECT 1 FROM po_replan_parent_wakes w WHERE w.prior_task_id=prior.id)
		AND NOT EXISTS(SELECT 1 FROM jobs busy WHERE busy.task_id=prior.id AND busy.status IN ('pending','submitted','running','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id WHERE i.parent_task_id=prior.id AND child.status<>'completed')
		AND NOT EXISTS(SELECT 1 FROM po_assignment_plans plan JOIN po_assignment_plan_rows r ON r.plan_job_id=plan.job_id AND r.item_key<>''
			LEFT JOIN tasks child ON child.id=r.child_task_id WHERE plan.parent_task_id=prior.id AND `+incompletePlanRow+`)
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshots b JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id LEFT JOIN tasks c ON c.id=i.child_id
			WHERE b.parent_id=prior.id AND b.status='planning' AND (i.disposition IN ('','blocked') OR (i.disposition='ready' AND COALESCE(c.status,'')<>'completed')))`,
		func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range jobs {
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		j := raw.job
		bound, valid, err := directRootAssignmentValid(tx, j)
		if err != nil {
			return err
		}
		if bound && valid {
			if err := s.enqueueParentOutcomeFollowup(tx, job{Project: j.Project}, j.Task, j.Agent, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Used both when selecting a pending worker job and at the native start gate.
// A hold added to the earlier scope after queueing parks this child only.
const replanChildReady = `NOT EXISTS(
	SELECT 1 FROM po_plan_supersessions x JOIN po_assignment_plans earlier ON earlier.job_id=x.prior_plan_id
	WHERE x.child_task_id=replan_worker.task_id AND NOT EXISTS(
		SELECT 1 FROM tasks prior JOIN projects p ON p.id=prior.project_id AND p.po_id=prior.owner_id
		JOIN project_tracked_issue_work current ON current.child_task_id=x.child_task_id AND current.project_id=p.id
		WHERE prior.id=earlier.parent_task_id AND p.id=replan_worker.project_id AND p.stopped=0 AND ` + replanParentOpen + `
		AND NOT EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=prior.id AND old.status IN ('submitted','running','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work w WHERE w.project_id=p.id AND w.source=current.source AND w.issue_id=current.issue_id AND w.child_task_id<>x.child_task_id
			AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=w.child_task_id AND h.status='active')
			OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=w.child_task_id AND a.status IN ('pending','denied'))
			OR EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=w.child_task_id AND old.status='uncertain')))
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues o JOIN jobs old ON old.source_id=o.source_id AND old.status='uncertain'
			WHERE old.project_id=p.id AND o.tracker=current.source AND o.issue_id=current.issue_id)))`

func bindRootReplan(tx *sql.Tx, j job, task, project, po, prior string) error {
	if prior == "" {
		return nil
	}
	var text string
	var replyBound bool
	err := tx.QueryRow(`SELECT source.text,EXISTS(SELECT 1 FROM message_replies reply JOIN messages target ON target.id=reply.parent_id
		WHERE reply.message_id=source.id AND target.room_id=source.room_id AND target.task_id=d.task_id AND target.project_id=d.project_id)
		FROM direct_root_assignments d JOIN tasks t ON t.id=d.task_id AND t.project_id=d.project_id AND t.owner_id=d.po_id
		JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
		JOIN jobs root_job ON root_job.id=? AND root_job.agent_id='root' AND root_job.kind='operator_message' AND root_job.source_id=?
		JOIN messages source ON source.id=root_job.source_id AND source.sender='operator' AND source.recipient='root' AND source.role='operator' AND source.room_id=?
		WHERE d.task_id=? AND d.project_id=? AND d.po_id=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=d.po_id))`,
		j.ID, j.Source, directRoom(operator, root), prior, project, po).Scan(&text, &replyBound)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("replan must name an earlier assignment in this project for the current project owner")
	}
	if err != nil {
		return err
	}
	if !replyBound && !slices.Contains(strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
	}), prior) {
		return workItemPlanning("operator input does not identify this earlier assignment")
	}
	if err = requireCurrentProjectSource(tx, project, j.Source); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO po_replan_assignments(task_id,prior_task_id) VALUES(?,?)`, task, prior)
	return err
}

type reconsiderationRow struct {
	runtimeapi.ReplanPlanRow
	plan    string
	ordinal int
}

func reconsiderationRows(tx *sql.Tx, req runtimeapi.Request, exact string) ([]reconsiderationRow, error) {
	if !req.InitialProjectPlan || req.IsolatedDirectAssignment {
		return nil, nil
	}
	type saved struct {
		plan, origin, item, status, hash string
		ordinal, index                   int
	}
	rows, err := querySlice(tx, `SELECT j.id,d.origin_id,r.item_key,r.status,r.action_sha256,r.ordinal,r.source_index
		FROM po_assignment_plan_rows r JOIN po_assignment_plans plan ON plan.job_id=r.plan_job_id
		JOIN jobs j ON j.id=plan.job_id AND j.task_id=plan.parent_task_id AND j.project_id=plan.project_id
		JOIN tasks prior ON prior.id=plan.parent_task_id AND prior.project_id=plan.project_id AND prior.owner_id=j.agent_id
		JOIN direct_root_assignments d ON d.task_id=prior.id AND d.project_id=plan.project_id AND d.po_id=j.agent_id
		JOIN task_origins authority ON authority.task_id=prior.id AND authority.message_id=d.origin_id
		JOIN messages source ON source.id=d.origin_id AND source.sender='operator' AND source.recipient='root' AND source.role='operator' AND source.room_id=?
		JOIN messages assignment ON assignment.id=d.assignment_id AND assignment.task_id=prior.id AND assignment.project_id=plan.project_id AND assignment.sender='root' AND assignment.recipient=d.po_id AND assignment.role='root'
		JOIN projects p ON p.id=plan.project_id AND p.po_id=d.po_id AND p.stopped=0
		WHERE p.id=? AND j.agent_id=? AND j.id<>? AND j.status='completed' AND `+admittedPlanDiagnostic+`
		AND (prior.id=? OR EXISTS(SELECT 1 FROM po_replan_assignments a WHERE a.task_id=? AND a.prior_task_id=prior.id))
		AND `+replanParentOpen+`
		AND NOT EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=prior.id AND old.id<>? AND old.status IN ('submitted','running','uncertain'))
		AND r.status IN ('blocked','pending') AND r.child_task_id IS NULL AND r.artifact_attempted=0 AND r.item_key<>''
		AND (?='' OR r.plan_job_id||'/'||r.item_key=?)
		AND NOT EXISTS(SELECT 1 FROM po_artifact_requests a WHERE a.plan_job_id=r.plan_job_id AND a.item_key=r.item_key)
		AND NOT EXISTS(SELECT 1 FROM po_plan_supersessions x WHERE x.prior_plan_id=r.plan_job_id AND x.prior_ordinal=r.ordinal)
		AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='job' AND retired.id IN (j.id,d.root_job_id)) OR (retired.kind='agent' AND retired.id=j.agent_id))
		ORDER BY j.rowid,r.ordinal`, func(r *sql.Rows) (saved, error) {
		var v saved
		err := r.Scan(&v.plan, &v.origin, &v.item, &v.status, &v.hash, &v.ordinal, &v.index)
		return v, err
	}, directRoom(operator, root), req.ProjectID, req.AgentID, req.ID, req.TaskID, req.TaskID, req.ID, exact, exact)
	if err != nil {
		return nil, err
	}
	var out []reconsiderationRow
	var lastPlan string
	var result runtimeapi.Result
	for _, row := range rows {
		if row.plan != lastPlan {
			if err = requireCurrentProjectSource(tx, req.ProjectID, row.origin); err != nil {
				if errors.Is(err, errWorkflow) {
					continue
				}
				return nil, err
			}
			var payload []byte
			if err = tx.QueryRow(`SELECT result FROM jobs WHERE id=?`, row.plan).Scan(&payload); err != nil {
				return nil, err
			}
			lastPlan = row.plan
			result, err = decodePersistedProductPlanResult(payload)
			if err != nil {
				result = runtimeapi.Result{}
				continue
			}
		}
		if row.index < 0 || row.index >= len(result.Actions) {
			continue
		}
		a := result.Actions[row.index]
		hash, err := planActionFingerprint(a)
		if err != nil {
			return nil, err
		}
		issue := issueRoleFor(a)
		if hash != row.hash || a.Type != "queue_work_item" || a.PlanKey != row.item || !planKeyPattern.MatchString(row.item) || a.Title == "" || len(a.Title) > 250 ||
			!issueSourcePattern.MatchString(issue.source) || !issueIDPattern.MatchString(issue.issue) || !issueRolePattern.MatchString(issue.role) ||
			(a.Project != "" && a.Project != req.ProjectID) {
			continue
		}
		unresolved, err := unresolvedEarlierDependencies(tx, row.plan, a.DependsOn)
		if err != nil {
			return nil, err
		}
		if row.status == "pending" && len(unresolved) == 0 {
			continue
		}
		available, err := replanIssueAvailable(tx, req.ProjectID, issue)
		if err != nil {
			return nil, err
		}
		if available {
			view := runtimeapi.ReplanPlanRow{
				Reference: row.plan + "/" + row.item, Title: a.Title,
				ExternalIssueSource: issue.source, ExternalIssueID: issue.issue, ExternalIssueRole: issue.role,
				UnresolvedPredecessors: unresolved,
			}
			if err := offerProductIndependence(tx, req, &view, row.plan, row.ordinal, a, issue); err != nil {
				return nil, err
			}
			out = append(out, reconsiderationRow{ReplanPlanRow: view, plan: row.plan, ordinal: row.ordinal})
		}
	}
	return out, nil
}

func offerReconsiderationRows(tx *sql.Tx, req *runtimeapi.Request) error {
	rows, err := reconsiderationRows(tx, *req, "")
	if err != nil {
		return err
	}
	used := 2 // JSON array delimiters.
	for _, row := range rows {
		payload, err := json.Marshal(row.ReplanPlanRow)
		if err != nil {
			return err
		}
		used += len(payload) + 1
		if used > parentOutcomeContextMaxBytes {
			break
		}
		req.ReplanPlanRows = append(req.ReplanPlanRows, row.ReplanPlanRow)
	}
	return nil
}

func unresolvedEarlierDependencies(tx *sql.Tx, plan string, dependencies []string) ([]string, error) {
	var unresolved []string
	for _, key := range dependencies {
		var status, child, phase string
		err := tx.QueryRow(effectivePlanDependency, plan, key).Scan(&status, &child, &phase)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var reviewed bool
		if status == "applied" && phase == "completed" {
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accepted_task_reports WHERE task_id=?)`, child).Scan(&reviewed); err != nil {
				return nil, err
			}
		}
		if !reviewed {
			unresolved = append(unresolved, plan+"/"+key)
		}
	}
	return unresolved, nil
}

func replanIssueAvailable(tx *sql.Tx, project string, issue trackedIssueRole) (bool, error) {
	var available bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_tracked_issues WHERE project_id=? AND source=? AND issue_id=?)
		AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work w JOIN tasks child ON child.id=w.child_task_id WHERE w.project_id=? AND w.source=? AND w.issue_id=?
			AND (w.work_role=? OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=child.id AND h.status='active')
			OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=child.id AND a.status IN ('pending','denied'))
			OR EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=child.id AND old.status='uncertain')))
		AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues o JOIN jobs old ON old.source_id=o.source_id AND old.status='uncertain' WHERE old.project_id=? AND o.tracker=? AND o.issue_id=?)`,
		project, issue.source, issue.issue, project, issue.source, issue.issue, issue.role, project, issue.source, issue.issue).Scan(&available)
	return available, err
}

func exactReconsideration(tx *sql.Tx, req runtimeapi.Request, a runtimeapi.Action, nextActions []runtimeapi.Action) (reconsiderationRow, error) {
	issue := issueRoleFor(a)
	if !slices.ContainsFunc(req.ReplanPlanRows, func(row runtimeapi.ReplanPlanRow) bool {
		return row.Reference == a.PlanPredecessor && row.ExternalIssueSource == issue.source && row.ExternalIssueID == issue.issue && row.ExternalIssueRole == issue.role
	}) {
		return reconsiderationRow{}, workItemPlanning("predecessor was not offered for this tracked work item")
	}
	rows, err := reconsiderationRows(tx, req, a.PlanPredecessor)
	if err != nil {
		return reconsiderationRow{}, err
	}
	if len(rows) != 1 || rows[0].ExternalIssueSource != issue.source || rows[0].ExternalIssueID != issue.issue || rows[0].ExternalIssueRole != issue.role {
		return reconsiderationRow{}, workItemPlanning("earlier plan row is no longer available for reconsideration")
	}
	row := rows[0]
	for _, ref := range row.UnresolvedPredecessors {
		if !slices.ContainsFunc(nextActions, func(next runtimeapi.Action) bool {
			return next.Type == "queue_work_item" && next.PlanPredecessor == ref && slices.Contains(a.DependsOn, next.PlanKey)
		}) {
			return reconsiderationRow{}, workItemPlanning("unresolved predecessor dependency must be re-declared in this plan: " + ref)
		}
	}
	return row, nil
}
