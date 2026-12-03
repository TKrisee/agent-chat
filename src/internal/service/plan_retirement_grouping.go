package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var invalidParentHoldGrouping = fmt.Errorf("%w: hold_task may accompany report_progress, but cannot be combined with queue_work_item, queue_worker, create_worker, create_one_shot_worker, accept_result, report, or request_approval", errWorkflow)

func isPOActionGroupingRejection(err error) bool {
	return errors.Is(err, invalidPlanRetirementGrouping) || errors.Is(err, invalidParentHoldGrouping)
}

const ordinaryGroupingKinds = "('assignment','po_continue','po_followup')"

// Diagnose ordinary parent grouping before checking current PO authority, so
// a late result cannot fall into a generic parent-blocking path after custody
// changes. Child review and separately scoped lanes keep their own validation.
func ordinaryGroupingRejection(tx *sql.Tx, j job, result runtimeapi.Result) error {
	if j.Request.Role != "po" || j.Task == "" ||
		(j.Kind != "assignment" && j.Kind != "po_continue" && j.Kind != "po_followup") ||
		j.Request.IndependentParentOutcome || j.Request.IsolatedDirectAssignment || j.Request.PlanRetirementOnly {
		return nil
	}
	var hold, advance, retire, plan bool
	for _, action := range result.Actions {
		switch action.Type {
		case "hold_task":
			hold = true
		case "retire_plan_row":
			retire = true
		case "queue_work_item", "queue_worker", "create_worker", "create_one_shot_worker", "accept_result", "report", "request_approval":
			advance = true
			plan = plan || isPlanWorkAction(action)
		}
	}
	grouping := hold && advance
	retirementGrouping := j.Request.InitialProjectPlan && retire && plan
	if !grouping && !retirementGrouping {
		return nil
	}
	var ordinary bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks t WHERE t.id=?
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM po_followups f WHERE f.source_id=? AND f.phase='review')
		AND NOT EXISTS(SELECT 1 FROM independent_parent_wakes w WHERE w.wake_source_id=?))`, j.Task, j.Source, j.Source).Scan(&ordinary)
	if err != nil || !ordinary {
		return err
	}
	if grouping {
		return invalidParentHoldGrouping
	}
	return invalidPlanRetirementGrouping
}

// A legacy parent with no direct ledger may still get a read-only Root report.
// A direct ledger that exists but no longer binds current authority cannot
// fall back to the legacy path.
func groupingOriginCurrent(tx *sql.Tx, j job) (direct, current bool, err error) {
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_root_assignments WHERE task_id=?),
		EXISTS(SELECT 1 FROM jobs current
		 JOIN tasks t ON t.id=current.task_id AND t.status='assigned' AND t.owner_id=current.agent_id
		 JOIN projects p ON p.id=current.project_id AND p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
		 JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po'
		 WHERE current.id=? AND current.kind=? AND current.kind IN `+ordinaryGroupingKinds+`
		  AND current.task_id=? AND current.project_id=? AND current.agent_id=? AND current.source_id=?
		  AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		  AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		  AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>current.id AND other.status='uncertain')
		  AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
			OR (r.kind='agent' AND r.id=po.id) OR (r.kind='job' AND r.id=current.id)))`,
		j.Task, j.ID, j.Kind, j.Task, j.Project, j.Agent, j.Source).Scan(&direct, &eligible)
	if err != nil || !eligible || !direct {
		return direct, eligible, err
	}
	var assignment rawJob
	err = tx.QueryRow(`SELECT a.id,a.agent_id,a.project_id,a.task_id,a.source_id,a.kind,a.request
		FROM direct_root_assignments d JOIN jobs a ON a.task_id=d.task_id AND a.source_id=d.assignment_id
			AND a.project_id=d.project_id AND a.agent_id=d.po_id AND a.kind='assignment'
		WHERE d.task_id=? AND d.project_id=? AND d.po_id=?
		  AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=a.id)`,
		j.Task, j.Project, j.Agent).Scan(&assignment.ID, &assignment.Agent, &assignment.Project,
		&assignment.Task, &assignment.Source, &assignment.Kind, &assignment.request)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if err := assignment.decodeRequest(); err != nil {
		return true, false, err
	}
	_, current, err = directRootAssignmentValid(tx, assignment.job)
	return true, current, err
}

func planRetirementGroupingCurrent(tx *sql.Tx, j job) (bound, current bool, err error) {
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_retirement_group_corrections WHERE source_id=?)", j.Source).Scan(&bound)
	if err != nil || !bound {
		return
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_retirement_group_corrections c
		JOIN jobs failed ON failed.id=c.rejected_job_id AND failed.task_id=? AND failed.project_id=? AND failed.agent_id=?
			AND failed.status='completed' AND failed.diagnostic IN (?,?) AND failed.result IS NOT NULL
		JOIN po_followups f ON f.source_id=c.source_id
		JOIN tasks t ON t.id=failed.task_id AND t.project_id=failed.project_id AND t.owner_id=failed.agent_id AND t.status='assigned'
		JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
		JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=p.po_id AND d.assignment_id=f.assignment_id
		WHERE c.source_id=?
		AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
		AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
		AND NOT EXISTS(SELECT 1 FROM task_holds WHERE task_id=t.id AND status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals WHERE task_id=t.id AND status='pending')
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>? AND other.rowid>failed.rowid)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
			OR (r.kind='agent' AND r.id=p.po_id) OR (r.kind='job' AND r.id IN (failed.id,d.root_job_id))))`,
		j.Task, j.Project, j.Agent, invalidPlanRetirementGrouping.Error(), invalidParentHoldGrouping.Error(), j.Source, j.ID).Scan(&current)
	if err == nil && current {
		_, current, err = groupingOriginCurrent(tx, j)
	}
	return
}

func groupingOutcomeCurrent(tx *sql.Tx, j job) (bool, error) {
	bound, current, err := planRetirementGroupingCurrent(tx, j)
	if err != nil || bound {
		return current, err
	}
	_, current, err = groupingOriginCurrent(tx, j)
	return current, err
}

// Only a cleanly rolled-back ordinary planning proposal can request a fresh
// correction. The stored result is diagnostic evidence, never executable input.
func (s *Service) handlePlanRetirementGrouping(tx *sql.Tx, j job, invalid error, result runtimeapi.Result, rolledBack bool) (bool, error) {
	var isCorrection bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_retirement_group_corrections WHERE source_id=?)", j.Source).Scan(&isCorrection); err != nil {
		return false, err
	}
	if !isCorrection && (!rolledBack || !isPOActionGroupingRejection(invalid) ||
		j.Request.IndependentParentOutcome || j.Request.IsolatedDirectAssignment || j.Request.PlanRetirementOnly) {
		return false, nil
	}
	if !isCorrection {
		var distinctLane bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshots WHERE parent_id=?)
			OR EXISTS(SELECT 1 FROM independent_parent_wakes WHERE wake_source_id=?)`,
			j.Task, j.Source).Scan(&distinctLane); err != nil || distinctLane {
			return false, err
		}
	}
	var direct, current bool
	var err error
	if isCorrection {
		_, current, err = planRetirementGroupingCurrent(tx, j)
	} else {
		direct, current, err = groupingOriginCurrent(tx, j)
	}
	if err != nil {
		return true, err
	}
	if !current {
		// Record the rejected attempt without touching a newer or protected task.
		// A parent left with no other owner gets one read-only disposition.
		_, err := s.disposeStaleGrouping(tx, j, invalid, result, false)
		return true, err
	}
	// A genuine unfinished-plan report belongs to the existing retirement path.
	if isCorrection && invalid.Error() == planReportRejection {
		return false, nil
	}
	if !isCorrection {
		po, err := getAgent(tx, j.Agent)
		if err != nil {
			return false, err
		}
		var guarded bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs newer JOIN jobs failed ON failed.id=?
			WHERE newer.task_id=failed.task_id AND newer.rowid>failed.rowid)`, j.ID).Scan(&guarded); err != nil {
			return false, err
		}
		if direct && !guarded {
			if j.Kind == "po_followup" {
				followup, err := readPOFollowup(tx, j.Source)
				if err != nil {
					return false, err
				}
				guarded = followup.ordinal >= 2
			}
			if !guarded {
				if err := s.poFollowThrough(tx, j, po, runtimeapi.Result{}, invalid.Error()); err != nil {
					return false, err
				}
				var queued bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_retirement_group_corrections WHERE rejected_job_id=?)", j.ID).Scan(&queued); err != nil {
					return false, err
				}
				if queued {
					if j.Kind == "assignment" {
						if _, err := tx.Exec(`INSERT INTO po_assignment_corrections(source_id)
							SELECT source_id FROM po_retirement_group_corrections WHERE rejected_job_id=? ON CONFLICT DO NOTHING`, j.ID); err != nil {
							return false, err
						}
					}
					return true, recordGroupingBlocker(tx, j, result)
				}
			}
		}
	}
	text := "The project owner's proposed plan mixed row retirement with staffing or dispatch. No actions applied and no extra correction was queued."
	if errors.Is(invalid, invalidParentHoldGrouping) {
		text = "The project owner combined a task hold with advancement. No actions applied and no extra correction was queued."
	}
	if isCorrection {
		text = "The project owner's one-time planning correction could not be applied. No actions from it were committed. The job diagnostic is available to the project owner."
	}
	if err := addMessage(tx, newID(), "service", j.Agent, "system", text, j.Project, j.Task); err != nil {
		return false, err
	}
	return true, workflowNotice(tx, j.Project, "retirement-grouping:"+j.ID, text)
}

// Save only material the normal PO-to-Root progress or hold route may
// disclose. Its private receipt records a proposal, never an applied action.
func recordGroupingBlocker(tx *sql.Tx, j job, result runtimeapi.Result) error {
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	private, err := poHasPrivateOperatorInput(tx, j, po)
	if err != nil || private {
		return err
	}
	blocker := groupingBlocker(j, result)
	if blocker == "" {
		return nil
	}
	id := newID()
	if err := addMessage(tx, id, "service", po.ID, "system", blocker, j.Project, j.Task); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)",
		"retirement-grouping-blocker:"+j.ID, id, j.Project)
	return err
}

// groupingBlocker selects the one hold or progress body that the normal
// PO-to-Root route could carry. Callers apply the private-input fence.
func groupingBlocker(j job, result runtimeapi.Result) string {
	var blocker string
	for _, action := range result.Actions {
		if (action.Type != "hold_task" && action.Type != "report_progress") ||
			(action.Recipient != "" && action.Recipient != root) ||
			(action.Project != "" && action.Project != j.Project) || action.Task != "" || action.ReplyTo != "" {
			continue
		}
		body := strings.TrimSpace(action.Body)
		if body == "" || len(body) > 4096 {
			continue
		}
		if action.Type == "hold_task" {
			return body
		}
		if blocker == "" {
			blocker = body
		}
	}
	return blocker
}

// Plain operator wording: no IDs or diagnostics. Root is named only because
// the same disposition always creates its report turn.
const (
	staleGroupingOperatorText   = "The assignment for “%s” changed before the project owner could use that plan. None of its proposed actions were applied. Root is checking what to do next."
	staleCorrectionOperatorText = "The assignment for “%s” changed before the project owner's planning correction could start, so it did not run. Root is checking what to do next."
)

// disposeStaleGrouping makes a grouping turn whose origin is no longer
// current visible once, without touching the task: a rejected result at
// apply, or (skipped) a pending correction dropped at claim. It acts only
// when nothing else owns the parent: the task is still assigned to the
// project's current PO, with no hold, pending approval, later or live job,
// stop, or retirement. Root gets one taskless text-only report turn on the
// existing grouping key of this job, so the job stays the parent's latest;
// the operator gets one plain notice. No action, status, owner or PO work
// changes. It reports whether it made the disposition.
func (s *Service) disposeStaleGrouping(tx *sql.Tx, j job, invalid error, result runtimeapi.Result, skipped bool) (bool, error) {
	if j.Task == "" || j.Project == "" {
		return false, nil
	}
	var title string
	err := tx.QueryRow(`SELECT t.title FROM tasks t
		JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
		JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po'
		WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='assigned'
		AND NOT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key IN (?,?))
		AND NOT EXISTS(SELECT 1 FROM po_retirement_group_corrections c JOIN workflow_notices n
			ON n.event_key IN (?||c.rejected_job_id, 'retirement-grouping:'||c.rejected_job_id) WHERE c.source_id=?)
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM jobs failed JOIN jobs other ON other.task_id=failed.task_id AND other.id<>failed.id
			WHERE failed.id=? AND (other.rowid>failed.rowid OR other.status IN ('pending','submitted','running','uncertain')))
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=po.id)
			OR (r.kind='job' AND (r.id=?
				OR r.id IN (SELECT rejected_job_id FROM po_retirement_group_corrections WHERE source_id=?)
				OR r.id IN (SELECT d.root_job_id FROM direct_root_assignments d WHERE d.task_id=t.id)
				OR r.id IN (SELECT a.id FROM direct_root_assignments d JOIN jobs a ON a.task_id=d.task_id
					AND a.source_id=d.assignment_id AND a.kind='assignment' WHERE d.task_id=t.id))))`,
		j.Task, j.Project, j.Agent, planRetirementGroupingRootKey(j.ID), "retirement-grouping:"+j.ID,
		planRetirementGroupingRootKey(""), j.Source, j.ID, j.ID, j.Source).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return false, err
	}
	// The same fence as recordGroupingBlocker and the PO-to-Root output route.
	private, err := poHasPrivateOperatorInput(tx, j, po)
	if err != nil {
		return false, err
	}
	var blocker string
	if !private {
		blocker = groupingBlocker(j, result)
		if blocker == "" {
			err = tx.QueryRow(`SELECT m.text FROM workflow_notices n JOIN messages m ON m.id=n.message_id
				WHERE n.project_id=? AND m.task_id=? AND m.sender='service' AND m.recipient=?
				AND n.event_key='retirement-grouping-blocker:'||(SELECT rejected_job_id FROM po_retirement_group_corrections WHERE source_id=?)`,
				j.Project, j.Task, j.Agent, j.Source).Scan(&blocker)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
		}
	}
	source := newID()
	fact := fmt.Sprintf("The app rejected PO planning job %s for task %s before applying any proposed app actions because the task's assignment authority is no longer current. The task's status and owner were left unchanged, and no PO correction or dispatch is queued.", j.ID, j.Task)
	text := staleGroupingOperatorText
	if skipped {
		fact = fmt.Sprintf("The app skipped pending PO planning correction job %s for task %s before it started because the task's assignment authority is no longer current. The task's status and owner were left unchanged, and no PO correction or dispatch is queued.", j.ID, j.Task)
		text = staleCorrectionOperatorText
	}
	switch {
	case errors.Is(invalid, invalidParentHoldGrouping):
		fact += " A hold may accompany report_progress. Dispatch and other advancement require a separate eligible turn."
	case errors.Is(invalid, invalidPlanRetirementGrouping):
		fact += " Keep row retirement separate from staffing and dispatch."
	}
	if blocker != "" {
		fact += " The appointed PO proposed this blocker in the rejected result, quoted as evidence: " + strconv.Quote(blocker)
	}
	if err := addMessage(tx, source, "service", root, "system", fact, j.Project, ""); err != nil {
		return false, err
	}
	if _, err := tx.Exec("INSERT INTO task_internal_wakes(source_id) VALUES(?)", source); err != nil {
		return false, err
	}
	if _, err := tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)",
		planRetirementGroupingRootKey(j.ID), source, j.Project); err != nil {
		return false, err
	}
	owner, err := getAgent(tx, root)
	if err != nil {
		return false, err
	}
	if err := s.enqueue(tx, owner, j.Project, "", source, "task_blocked",
		fact+" Tell the operator what failed and that no actions were applied. Use only these pinned facts. Return text only. Do not retry, delegate, request approval, change the task, or claim that a particular route is available now."); err != nil {
		return false, err
	}
	// One plain operator notice in the Root conversation, on this job's
	// grouping key.
	if err := bindStaleGroupingNotice(tx, "retirement-grouping:"+j.ID, j.Project, j.Task, strings.Replace(text, "%s", title, 1)); err != nil {
		return false, err
	}
	return true, nil
}

// bindStaleGroupingNotice writes one operator notice through the Root
// conversation route under a caller-chosen ID and keys it once on that ID.
func bindStaleGroupingNotice(tx *sql.Tx, key, project, task, text string) error {
	id := newID()
	if err := operatorRootNoticeWithID(tx, id, project, task, text); err != nil {
		return err
	}
	_, err := tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)", key, id, project)
	return err
}

const planRetirementGroupingRootClass = "plan-retirement-grouping:"

func planRetirementGroupingRootKey(correction string) string {
	return correctionPreapplyRootKey(planRetirementGroupingRootClass + correction)
}

func (s *Service) wakeRootAfterPlanRetirementGrouping(tx *sql.Tx, j job, invalid error, result runtimeapi.Result) error {
	current, err := groupingOutcomeCurrent(tx, j)
	if err != nil || !current {
		return err
	}
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs failed
		JOIN tasks t ON t.id=failed.task_id AND t.status='assigned' AND t.owner_id=failed.agent_id
		JOIN projects p ON p.id=failed.project_id AND p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
		WHERE failed.id=? AND t.id=? AND failed.project_id=? AND failed.agent_id=? AND failed.status='completed'
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>failed.id
			AND (other.rowid>failed.rowid OR other.status IN ('pending','submitted','running','uncertain')))
		AND NOT EXISTS(SELECT 1 FROM po_retirement_group_corrections c WHERE c.rejected_job_id=failed.id)
		AND NOT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?)
		AND NOT EXISTS(SELECT 1 FROM jobs active
			JOIN task_local_supervisions supervision ON supervision.source_id=active.source_id
			JOIN task_holds h ON h.job_id=supervision.hold_job_id
			WHERE h.task_id=t.id AND active.status IN ('pending','submitted','running','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
			OR (r.kind='agent' AND r.id=t.owner_id) OR (r.kind='job' AND r.id=failed.id)))`,
		j.ID, j.Task, j.Project, j.Agent, planRetirementGroupingRootKey(j.ID)).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	// Keep an available authenticated continuation usable during Root's
	// assessment. Otherwise make the inactive parent visibly blocked.
	resumable, err := s.continuationEligible(tx, j.Task, "assigned")
	if err != nil {
		return err
	}
	if !resumable {
		if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=? AND status='assigned' AND owner_id=?", j.Task, j.Agent); err != nil {
			return err
		}
		if err := s.recordIndependentParentSource(tx, j.ID); err != nil {
			return err
		}
		if err := s.reconcileAfterCompletion(tx, j.Project); err != nil {
			return err
		}
		var independentlyOwned bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM independent_parent_wakes w
			JOIN jobs owner ON (owner.source_id=w.wake_source_id OR owner.task_id=w.next_task_id)
			WHERE w.source_job_id=? AND owner.status IN ('pending','submitted','running'))`, j.ID).Scan(&independentlyOwned)
		if err != nil || independentlyOwned {
			return err
		}
	}
	if err := recordGroupingBlocker(tx, j, result); err != nil {
		return err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	private, err := poHasPrivateOperatorInput(tx, j, po)
	if err != nil {
		return err
	}
	var blocker string
	if !private {
		err = tx.QueryRow(`SELECT m.text FROM workflow_notices n JOIN messages m ON m.id=n.message_id
			WHERE n.project_id=? AND m.task_id=? AND m.sender='service' AND m.recipient=?
			AND n.event_key IN (?, 'retirement-grouping-blocker:'||(SELECT rejected_job_id FROM po_retirement_group_corrections WHERE source_id=?))
			ORDER BY m.seq DESC LIMIT 1`, j.Project, j.Task, j.Agent, "retirement-grouping-blocker:"+j.ID, j.Source).Scan(&blocker)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	source := newID()
	fact := fmt.Sprintf("The app rejected PO planning job %s for task %s before applying any proposed app actions. No automatic PO correction is queued.", j.ID, j.Task)
	switch {
	case errors.Is(invalid, invalidParentHoldGrouping):
		fact += " A hold may accompany report_progress. Dispatch and other advancement require a separate eligible turn."
	case errors.Is(invalid, invalidPlanRetirementGrouping):
		fact += " Keep row retirement separate from staffing and dispatch."
	}
	if blocker != "" {
		fact += " The appointed PO proposed this blocker in the rejected result, quoted as evidence: " + strconv.Quote(blocker)
	}
	if err := addMessage(tx, source, "service", root, "system", fact, j.Project, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO task_internal_wakes(source_id) VALUES(?)", source); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)",
		planRetirementGroupingRootKey(j.ID), source, j.Project); err != nil {
		return err
	}
	owner, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.enqueue(tx, owner, j.Project, "", source, "task_blocked",
		fact+" Tell the operator what failed and that no actions were applied. Keep the current task's normal recovery routes separate. Use only these pinned facts. Return text only. Do not retry, delegate, request approval, release a hold, or claim that a particular route is available now.")
}

func deliverPlanRetirementGroupingRootReport(tx *sql.Tx, a agent, j job, body, correction string) error {
	if j.Task != "" {
		return fmt.Errorf("%w: planning correction report must be taskless", errWorkflow)
	}
	if strings.TrimSpace(body) == "" {
		return nil
	}
	key := correctionPreapplyReportKey(planRetirementGroupingRootClass + correction)
	var deliver bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs active
		JOIN workflow_notices wake ON wake.message_id=active.source_id AND wake.event_key=? AND wake.project_id=active.project_id
		JOIN jobs failed ON failed.id=? AND failed.project_id=active.project_id AND failed.kind IN `+ordinaryGroupingKinds+` AND failed.task_id IS NOT NULL
			AND failed.status='completed'
			AND (failed.diagnostic IN (?,?) OR EXISTS(SELECT 1 FROM po_retirement_group_corrections c WHERE c.source_id=failed.source_id))
		JOIN agents po ON po.id=failed.agent_id AND po.project_id=failed.project_id AND po.role='po'
		WHERE active.id=? AND active.agent_id='root' AND active.kind='task_blocked' AND active.task_id IS NULL
		AND active.status IN ('submitted','running')
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=failed.task_id)
		AND NOT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?))`,
		planRetirementGroupingRootKey(correction), correction, invalidPlanRetirementGrouping.Error(), invalidParentHoldGrouping.Error(), j.ID, key).Scan(&deliver)
	if err != nil || !deliver {
		return err
	}
	id, err := outputMessage(tx, a, operator, j, strings.TrimSpace(body), nil)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)", key, id, j.Project)
	return err
}
