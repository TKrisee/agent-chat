package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type poFollowup struct {
	trigger, phase, assignment, note, review string
	ordinal                                  int
}

func readPOFollowup(tx *sql.Tx, source string) (f poFollowup, err error) {
	err = tx.QueryRow(`SELECT trigger_id,phase,assignment_id,COALESCE(note_id,''),COALESCE(review_id,''),ordinal FROM po_followups WHERE source_id=?`, source).Scan(&f.trigger, &f.phase, &f.assignment, &f.note, &f.review, &f.ordinal)
	return
}
func (s *Service) poAssignmentSource(tx *sql.Tx, j job, po string) (string, error) {
	var id string
	var count int
	assignmentTask := j.Task
	var parent string
	if err := tx.QueryRow("SELECT parent_task_id FROM po_work_items WHERE child_task_id=?", j.Task).Scan(&parent); err == nil {
		assignmentTask = parent
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err := tx.QueryRow(`SELECT count(*),COALESCE(min(m.id),'') FROM jobs a JOIN messages m ON m.id=a.source_id WHERE a.task_id=? AND a.project_id=? AND a.agent_id=? AND a.kind='assignment' AND (a.status='completed' OR a.id=?) AND (COALESCE(a.diagnostic,'')='' OR EXISTS(SELECT 1 FROM po_assignment_plan_recoveries r JOIN po_assignment_plans plan ON plan.job_id=r.job_id WHERE r.job_id=a.id AND (r.outcome='admitted' OR (r.outcome='rejected' AND r.reason='invalid runtime result: assignment plan requires unique work row keys' AND EXISTS(SELECT 1 FROM po_assignment_plan_row_retries retry WHERE retry.job_id=r.job_id AND retry.first_reason=r.reason AND retry.outcome='admitted'))) AND r.original_diagnostic=a.diagnostic AND plan.parent_task_id=a.task_id AND plan.project_id=a.project_id)) AND m.task_id=a.task_id AND m.project_id=a.project_id AND m.sender=? AND m.recipient=? AND m.role='root' AND m.room_id=? AND length(trim(m.text))>0`, assignmentTask, j.Project, po, j.ID, root, po, directRoom(root, po)).Scan(&count, &id)
	if err != nil {
		return "", err
	}
	if count == 0 {
		err = tx.QueryRow(`SELECT count(DISTINCT b.assignment_id),COALESCE(min(b.assignment_id),'') FROM backlog_snapshots b JOIN backlog_plan_turns turn ON turn.snapshot_id=b.id JOIN jobs plan ON plan.source_id=turn.source_id AND plan.kind='po_backlog_plan' AND plan.agent_id=b.po_id AND plan.project_id=b.project_id AND plan.status='completed' AND COALESCE(plan.diagnostic,'')='' JOIN messages m ON m.id=b.assignment_id AND m.sender='service' AND m.role='system' AND m.recipient=b.po_id AND m.task_id=b.parent_id JOIN messages origin ON origin.id=b.id AND origin.sender='operator' AND origin.role='operator' AND origin.project_id=b.project_id WHERE b.parent_id=? AND b.project_id=? AND b.po_id=?`, assignmentTask, j.Project, po).Scan(&count, &id)
		if err != nil {
			return "", err
		}
	}
	if count == 0 {
		err = tx.QueryRow(`SELECT count(DISTINCT m.id),COALESCE(min(m.id),'') FROM jobs a JOIN messages m ON m.id=a.source_id JOIN po_followups f ON f.assignment_id=m.id AND f.trigger_id=a.id JOIN po_assignment_corrections c ON c.source_id=f.source_id JOIN jobs correction ON correction.source_id=f.source_id AND correction.task_id=a.task_id AND correction.project_id=a.project_id AND correction.agent_id=a.agent_id AND correction.kind='po_followup' WHERE a.task_id=? AND a.project_id=? AND a.agent_id=? AND a.kind='assignment' AND a.status='completed' AND (correction.id=? OR (correction.status='completed' AND COALESCE(correction.diagnostic,'')='') OR EXISTS (SELECT 1 FROM po_followups next JOIN jobs current ON current.source_id=next.source_id WHERE next.trigger_id=a.id AND next.assignment_id=m.id AND next.ordinal>f.ordinal AND (current.id=? OR (current.status='completed' AND COALESCE(current.diagnostic,'')='')) AND current.task_id=a.task_id AND current.project_id=a.project_id AND current.agent_id=a.agent_id AND current.kind='po_followup')) AND m.task_id=a.task_id AND m.project_id=a.project_id AND m.sender=? AND m.recipient=? AND m.role='root' AND m.room_id=? AND length(trim(m.text))>0`, assignmentTask, j.Project, po, j.ID, j.ID, root, po, directRoom(root, po)).Scan(&count, &id)
		if err != nil {
			return "", err
		}
	}
	if count == 0 {
		if source, ok, err := operatorAssignmentSource(tx, assignmentTask, j.Project, po, j.ID); err != nil {
			return "", err
		} else if ok {
			return source, nil
		}
		_, recovered, ok, err := s.recoveredTitledAssignment(tx, assignmentTask, j.Project, po)
		if err != nil {
			return "", err
		}
		if ok {
			return recovered, nil
		}
		recovered, ok, err = s.legacyApprovalAssignment(tx, assignmentTask, j.Project, po)
		if err != nil {
			return "", err
		}
		if ok {
			return recovered, nil
		}
	}
	if count != 1 {
		return "", fmt.Errorf("%w: original PO assignment is unavailable", errWorkflow)
	}
	return id, nil
}
func (s *Service) poFollowThrough(tx *sql.Tx, j job, a agent, result runtimeapi.Result, correction ...string) error {
	return s.poFollowThroughFeedback(tx, j, a, result, "", correction...)
}
func (s *Service) poFollowThroughFeedback(tx *sql.Tx, j job, a agent, result runtimeapi.Result, feedback string, correction ...string) error {
	if a.Role != "po" || j.Task == "" || (j.Kind != "assignment" && j.Kind != "po_continue" && j.Kind != "review" && j.Kind != "po_followup" && j.Kind != "approval_approved" && j.Kind != "approval_denied") {
		return nil
	}
	if j.Kind == "po_followup" {
		if assessment, err := productPlanningWakeAssessment(tx, j); err != nil || assessment != "" {
			return err
		}
	}
	for _, action := range result.Actions {
		if action.Type != "post_group" && action.Type != "accept_result" && action.Type != "create_worker" && action.Type != "create_one_shot_worker" && action.Type != "report_progress" && action.Type != "retire_plan_row" {
			return nil
		}
	}
	var phase, owner string
	var stopped int
	err := tx.QueryRow(`SELECT t.status,t.owner_id,p.stopped FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=? WHERE t.id=? AND p.id=?`, a.ID, j.Task, j.Project).Scan(&phase, &owner, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner != a.ID || stopped != 0 || (phase != "assigned" && phase != "review" && phase != "accepted") {
		return nil
	}
	if j.Request.POApprovalDenialAck && phase == "assigned" {
		if _, err := tx.Exec(`INSERT INTO po_denial_followthrough(denial_job_id) VALUES(?) ON CONFLICT(denial_job_id) DO NOTHING`, j.ID); err != nil {
			return err
		}
	}
	var other, approvals int
	if err = tx.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE task_id=? AND id<>? AND status IN ('pending','submitted','running','uncertain') AND NOT EXISTS(SELECT 1 FROM scope_draft_confirmations c WHERE c.task_id=jobs.task_id AND c.review_job_id=jobs.id AND jobs.status='uncertain')),(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')`, j.Task, j.ID, j.Task).Scan(&other, &approvals); err != nil {
		return err
	}
	if other != 0 || approvals != 0 {
		return nil
	}
	if len(correction) == 0 {
		var outcomes int
		if err := tx.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, j.Task).Scan(&outcomes); err != nil {
			return err
		}
		if outcomes != 0 {
			return nil
		}
	}
	var children int
	if err := tx.QueryRow(`SELECT count(*) FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=? AND c.status IN ('queued','review','accepted') AND NOT (c.status='queued' AND EXISTS(SELECT 1 FROM po_work_dependencies d JOIN tasks prerequisite ON prerequisite.id=d.prerequisite_task_id WHERE d.child_task_id=c.id AND prerequisite.status!='completed'))`, j.Task).Scan(&children); err != nil {
		return err
	}
	if children != 0 && len(correction) == 0 {
		return nil
	}

	f := poFollowup{trigger: j.ID, phase: phase}
	if j.Kind == "po_followup" {
		f, err = readPOFollowup(tx, j.Source)
		if err != nil {
			return err
		}
		var planning int
		if err = tx.QueryRow(`SELECT count(*) FROM po_planning_wakes WHERE source_id=?`, j.Source).Scan(&planning); err != nil {
			return err
		}
		if planning != 0 {
			var keepCleanTrigger bool
			if len(correction) != 0 {
				keepCleanTrigger, err = acceptedBacklogFollowupCurrent(tx, j, a)
				if err != nil {
					return err
				}
			}
			// A rejected proposal cannot authenticate its own correction.
			if !keepCleanTrigger {
				f.trigger = j.ID
				f.ordinal = 0
			} else if f.ordinal < 2 {
				var occupied bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_followups WHERE trigger_id=? AND phase=? AND ordinal=?)`,
					f.trigger, phase, f.ordinal+1).Scan(&occupied); err != nil {
					return err
				}
				if occupied {
					f.ordinal = 2
				}
			}
		} else if f.phase != phase {
			f.ordinal = 0
		}
		f.phase = phase
	} else {
		f.assignment, err = s.poAssignmentSource(tx, j, a.ID)
		if err != nil {
			return err
		}
		if j.Kind == "po_continue" || j.Kind == "approval_approved" || j.Kind == "approval_denied" {
			f.note = j.Source
		}
		if j.Kind == "review" {
			err = tx.QueryRow(`SELECT COALESCE((SELECT m.id FROM jobs c JOIN messages m ON m.id=c.source_id WHERE c.task_id=? AND c.project_id=? AND c.agent_id=? AND c.kind='po_continue' AND c.status='completed' AND m.sender=? AND m.recipient=? AND m.role='operator' AND m.room_id=? ORDER BY c.rowid DESC LIMIT 1),'')`, j.Task, j.Project, a.ID, operator, a.ID, directRoom(operator, a.ID)).Scan(&f.note)
			if err != nil {
				return err
			}
		}
		if j.Kind == "review" {
			f.review = j.Source
		}
		if (j.Kind == "approval_approved" || j.Kind == "approval_denied") && (phase == "review" || phase == "accepted") {
			err = tx.QueryRow(`SELECT COALESCE((SELECT r.source_id FROM jobs r WHERE r.task_id=? AND r.project_id=? AND r.agent_id=? AND r.kind='review' AND r.status='completed' AND COALESCE(r.diagnostic,'')='' ORDER BY r.rowid DESC LIMIT 1),'')`, j.Task, j.Project, a.ID).Scan(&f.review)
			if err != nil {
				return err
			}
		}
	}
	if phase == "review" || phase == "accepted" {
		if f.review == "" {
			return fmt.Errorf("%w: original worker review unavailable", errWorkflow)
		}
		if _, err := activeReviewWorker(tx, job{Task: j.Task, Project: j.Project, Kind: "review", Source: f.review}, a.ID); err != nil {
			return err
		}
	}
	if f.ordinal >= 2 {
		saved, err := acceptedBacklogFollowupCurrent(tx, j, a)
		if err != nil {
			return err
		}
		if saved {
			var snapshot string
			if err := tx.QueryRow(`SELECT id FROM backlog_snapshots WHERE parent_id=? AND project_id=? AND po_id=?`, j.Task, j.Project, a.ID).Scan(&snapshot); err != nil {
				return err
			}
			if err := recordBacklogTransferAssessmentAnchor(tx, snapshot, j.ID); err != nil {
				return err
			}
			outcome, err := s.snapshotFollowupEnded(tx, j.Task, j.ID)
			if err != nil || outcome == snapshotQuiet {
				return err
			}
			if outcome == snapshotContinue {
				message := "The project owner reached the follow-up limit. Independently eligible work from the saved backlog can continue."
				if len(correction) != 0 {
					message = "The follow-up proposal was rejected and no proposed actions were applied. Independently eligible work from the saved backlog can continue."
				}
				return workflowNotice(tx, j.Project, "backlog-followup-ended:"+j.ID, message)
			}
			// Nothing is left under the parent: escalate once per plan.
			return s.escalateExhaustedSnapshot(tx, j, a, phase, "The project owner did not choose a next task action after two follow-up turns. The task needs a decision; no further work was dispatched by the service.")
		}
		if j.Kind == "po_followup" && phase == "assigned" && len(result.Actions) == 0 && len(correction) == 0 && feedback == "" {
			waiting, err := waitingForProductQuestion(tx, j)
			if err != nil {
				return err
			}
			if waiting {
				return workflowNotice(tx, j.Project, "product-question-wait:"+j.Task,
					"The project owner is waiting for Root to relay the product question, for the operator to answer it, or for the answer to be assessed.")
			}
		}
		return s.escalatePOHold(tx, j, a, phase, "The project owner did not choose a next task action after two follow-up turns. The task needs a decision; no further work was dispatched by the service.", false, false)
	}
	f.ordinal++
	id := newID()
	if err := addMessage(tx, id, "service", a.ID, "system", "Continue the existing task without repeating prior effects.", j.Project, j.Task); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,note_id,review_id) VALUES(?,?,?,?,?,?,?)`, id, f.trigger, f.ordinal, f.phase, f.assignment, nullIfEmpty(f.note), nullIfEmpty(f.review)); err != nil {
		return err
	}
	if len(correction) > 0 && (correction[0] == invalidPlanRetirementGrouping.Error() || correction[0] == invalidParentHoldGrouping.Error()) {
		if _, err := tx.Exec(`INSERT INTO po_retirement_group_corrections(source_id,rejected_job_id) VALUES(?,?)`, id, j.ID); err != nil {
			return err
		}
	}
	if len(correction) > 0 && correction[0] == invalidEmptyProductionReport.Error() {
		if _, err := tx.Exec("INSERT INTO po_empty_production_corrections(source_id,rejected_job_id) VALUES(?,?)", id, j.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO po_assignment_corrections(source_id) VALUES(?)", id); err != nil {
			return err
		}
	}
	if len(correction) > 0 && correction[0] == (&childPlanningConflictError{}).Error() {
		var parent string
		if err := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, j.Task).Scan(&parent); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_child_receipt_corrections(source_id,task_id,review_job_id,parent_task_id) VALUES(?,?,?,?)`, id, j.Task, j.ID, parent); err != nil {
			return err
		}
	}
	instruction := "Make the next safe decision for this same task using the pinned original assignment and task-scoped operator instructions. When instructions differ, follow the latest one within existing safety and authorization boundaries. Preserve scope, explicit holds, read-only and production restrictions; do not repeat prior effects or assume authorization. If a genuine blocker or deliberate hold prevents progress, use hold_task with its exact reason."
	if feedback != "" {
		instruction += " Review the artifact request feedback. Other valid plan actions may have applied; do not repeat them."
	}
	if len(correction) > 0 {
		instruction += " The prior proposal was rejected before applying it: " + correction[0] + " Correct the stated issue without repeating effects; choose a valid next action or an explicit hold."
		if correction[0] == fmt.Sprintf("%v: operator approval must be requested separately and a denial cannot dispatch work", errWorkflow) {
			instruction += " No actions from that proposal were applied. Put independent dispatch in a separate response, and submit each operator approval request alone. Use current receipts and preserve the authorized scope."
		}
		if correction[0] == invalidParentHoldGrouping.Error() {
			instruction += " No hold, progress note or dispatch from that result was applied. If the task must pause, use hold_task, optionally followed by report_progress to Root, with no advancement actions. If independent work is already authorized and ready, return queue_work_item without hold_task. Do not queue dependent verification until its real prerequisite exists."
		}
		if correction[0] == invalidPlanRetirementGrouping.Error() {
			instruction += " No retirement, staffing or dispatch from the rejected proposal was applied. Re-read the current rows and roster. If separately authorized work can start, propose only that dispatch and leave retirements for a separate result. If retirement is the next necessary action, use only retire_plan_row for exact offered rows. Do not mix retirement with staffing, dispatch or worker review. Preserve all holds, approvals and uncertain work."
		}
		if correction[0] == invalidEmptyProductionReport.Error() {
			instruction += " This is the one correction for the original production report. If authorized implementation is ready, create or use the appropriate worker and queue its scoped work. If the assignment only needs a recommendation, send it to Root with report_progress without completing the production task. For a genuine operator-owned choice or blocker, use the normal approval or hold. Do not send a final report until the required worker evidence exists. No part of the rejected report applied."
		}
		if correction[0] == (&childPlanningConflictError{}).Error() {
			instruction += " This turn is receipt-only: return accept_result then report, optionally report_progress; no other actions or attachments. Plan independent work in a later parent turn."
		}
	}
	switch phase {
	case "assigned":
		instruction += " If authorized and actionable, create the required team and use queue_work_item for independent work; use queue_worker only for legacy tasks. Otherwise use hold_task or request_approval."
	case "review":
		instruction += " Review the pinned worker result. Use accept_result then report if accepted, queue_worker for a justified revision, or hold_task/request_approval."
	case "accepted":
		instruction += " The worker result is already accepted: report to Root; do not call accept_result again or dispatch more work."
	}
	if phase == "assigned" && len(correction) == 0 {
		instruction, err = bindDenialFollowThrough(tx, j.Project, j.Task, a.ID, id, instruction)
		if err != nil {
			return err
		}
	}
	return s.enqueue(tx, a, j.Project, j.Task, id, "po_followup", instruction, j.ID)
}

// A clean acknowledgment can finish before the parent is eligible to plan.
// Bind its authenticated note when ordinary parent planning next becomes eligible.
func bindDenialFollowThrough(tx *sql.Tx, project, task, po, source, instruction string) (string, error) {
	var jobID, note string
	err := tx.QueryRow(`SELECT j.id,m.id FROM po_denial_followthrough d
		JOIN jobs j ON j.id=d.denial_job_id AND j.kind='approval_denied'
		JOIN messages m ON m.id=j.source_id AND m.task_id=j.task_id AND m.project_id=j.project_id
		JOIN po_followups f ON f.source_id=? AND f.phase='assigned' AND (f.note_id IS NULL OR f.note_id=m.id)
		WHERE d.followup_source_id IS NULL AND j.task_id=? AND j.project_id=? AND j.agent_id=?
		AND m.sender='operator' AND m.role='operator' AND m.recipient=j.agent_id AND m.room_id=?
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=j.task_id AND b.assignment_id=f.assignment_id)
		ORDER BY m.seq LIMIT 1`, source, task, project, po, directRoom(operator, po)).Scan(&jobID, &note)
	if errors.Is(err, sql.ErrNoRows) {
		return instruction, nil
	}
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(`UPDATE po_followups SET note_id=? WHERE source_id=?`, note, source); err != nil {
		return "", err
	}
	if _, err = tx.Exec(`UPDATE po_denial_followthrough SET followup_source_id=? WHERE denial_job_id=?`, source, jobID); err != nil {
		return "", err
	}
	return instruction + " The pinned operator note accompanies a denial and leaves the original proposal denied. If the note asks for evidence before making that decision, use relevant evidence already offered or delegate the missing evidence to an appropriate registered worker using the ordinary scoped work action. Keep that brief limited to the requested evidence and preserve existing authorization and review gates. Do not produce the missing evidence yourself, start the denied work, or re-ask for the decision before the requested evidence is available.", nil
}

func (s *Service) escalatePOHold(tx *sql.Tx, j job, a agent, phase, reason string, explicit, rootOwned bool) error {
	if err := moveTask(tx, j, phase, "blocked", a.ID, a.ID); err != nil {
		return err
	}
	if !explicit {
		var shared string
		err := tx.QueryRow(`SELECT m.text FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.project_id=? AND m.task_id=? AND m.sender=? AND m.recipient=? AND m.role='po' AND m.room_id=? AND length(trim(m.text))>0 ORDER BY m.seq DESC LIMIT 1`, j.Project, j.Task, a.ID, root, directRoom(a.ID, root)).Scan(&shared)
		if errors.Is(err, sql.ErrNoRows) {
			shared, err = s.legacyExhaustionProgress(tx, j, a)
			if err != nil {
				return err
			}
			if shared == "" {
				return poFollowupPauseNotice(tx, j, a, false)
			}
		}
		if err != nil {
			return err
		}
		source := newID()
		if err := addMessage(tx, source, a.ID, root, a.Role, shared, j.Project, j.Task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		if err := s.enqueue(tx, manager, j.Project, j.Task, source, "task_blocked", "The PO follow-through exhausted its bounded attempts. The source is the PO's explicitly Root-addressed task progress. Summarize the recorded blocker and ask only a specific decision actually requested in that source; do not invent missing details or ask a generic question."); err != nil {
			return err
		}
		return poFollowupPauseNotice(tx, j, a, true)
	}
	if err := workflowNotice(tx, j.Project, "blocked:"+j.ID, genericBlockedNotice); err != nil {
		return err
	}

	protected, err := poHasPrivateOperatorInput(tx, j, a)
	if err != nil {
		return err
	}
	if !rootOwned {
		return s.recordLocalPOHold(tx, j, a, phase, reason, protected)
	}
	rootReason := reason
	if protected && !rootOwned {
		if err := addMessage(tx, newID(), "service", operator, "system", reason, j.Project, j.Task); err != nil {
			return err
		}
		rootReason = "A task is blocked and needs a decision. The operator has the private details; do not infer or disclose them."
	}
	source := newID()
	if err := addMessage(tx, source, a.ID, root, a.Role, rootReason, j.Project, j.Task); err != nil {
		return err
	}
	if rootOwned {
		if _, err := tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
	}
	if explicit {
		assignment, err := s.poAssignmentSource(tx, j, a.ID)
		if err != nil {
			return err
		}
		var note, review string
		switch j.Kind {
		case "po_continue":
			note = j.Source
		case "review":
			review = j.Source
		case "po_followup":
			f, err := readPOFollowup(tx, j.Source)
			if err != nil {
				return err
			}
			note, review = f.note, f.review
		}
		if (phase == "review" || phase == "accepted") && review == "" {
			return fmt.Errorf("%w: held review receipt unavailable", errWorkflow)
		}
		if _, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,note_id,review_id,root_source_id,status) VALUES(?,?,?,?,?,?,?,?,?,'active')`, j.ID, j.Task, j.Project, a.ID, phase, assignment, nullIfEmpty(note), nullIfEmpty(review), source); err != nil {
			return err
		}
	}
	autoRootAvailable := rootOwned
	if rootOwned && explicit {
		var used int
		if err := tx.QueryRow(`SELECT count(*) FROM root_hold_decisions WHERE task_id=?`, j.Task).Scan(&used); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO root_owned_holds(job_id) VALUES(?)`, j.ID); err != nil {
			return err
		}
		autoRootAvailable = used == 0
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	instruction := "The project owner recorded a blocker. Determine whether an operator decision is actually required; if so, state the exact question and any supplied options, risks and recommendation. Do not invent missing choices or create a new task or assignment."
	if protected && !rootOwned {
		instruction = "The project owner recorded a task blocker with operator-private details. The operator has the exact details. Ask only whether an operator decision is needed; do not infer, reconstruct, or disclose private content."
	}
	if rootOwned && autoRootAvailable {
		instruction = "The project owner explicitly requests a Root-owned decision. If within existing scope and all stops and safeguards, use resolve_hold with this exact task and project and your decision as body; work resumes only through the appointed PO. Otherwise ask the operator a specific question with any supplied options and risks. Do not invent authorization."
	} else if rootOwned {
		instruction = "The project owner requests a decision, but Root's autonomous resolution for this task was already used. Preserve the hold. If a specific new decision genuinely requires operator authority, request a standalone approval with the exact question and context; otherwise take no action. Do not repeat the earlier decision or invent authorization."
	}
	return s.enqueue(tx, manager, j.Project, j.Task, source, "task_blocked", instruction)
}

// A local hold records the PO's task decision without asking Root or the
// operator to decide. Protected input stays in the PO's own task context.
func (s *Service) recordLocalPOHold(tx *sql.Tx, j job, a agent, phase, reason string, protected bool) error {
	assignment, err := s.poAssignmentSource(tx, j, a.ID)
	if err != nil {
		return err
	}
	var note, review string
	switch j.Kind {
	case "po_continue":
		note = j.Source
	case "review":
		review = j.Source
	case "po_followup":
		f, err := readPOFollowup(tx, j.Source)
		if err != nil {
			return err
		}
		note, review = f.note, f.review
	}
	if (phase == "review" || phase == "accepted") && review == "" {
		return fmt.Errorf("%w: held review receipt unavailable", errWorkflow)
	}
	shared := reason
	if protected {
		if err := addMessage(tx, newID(), a.ID, a.ID, a.Role, reason, j.Project, j.Task); err != nil {
			return err
		}
		shared = "The project owner recorded a task-local hold; details remain in the task owner's private context."
	}
	source := newID()
	if err := addMessage(tx, source, a.ID, root, a.Role, shared, j.Project, j.Task); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, source); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,note_id,review_id,root_source_id,status) VALUES(?,?,?,?,?,?,?,?,?,'active')`, j.ID, j.Task, j.Project, a.ID, phase, assignment, nullIfEmpty(note), nullIfEmpty(review), source); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO task_local_holds(job_id) VALUES(?)`, j.ID); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO task_local_supervision_candidates(hold_job_id) VALUES(?)`, j.ID)
	return err
}
func (s *Service) poHoldAction(tx *sql.Tx, j job, a agent, action runtimeapi.Action) error {
	if j.Kind != "assignment" && j.Kind != "po_continue" && j.Kind != "review" && j.Kind != "po_followup" {
		return fmt.Errorf("%w: hold requires an active task decision", errWorkflow)
	}
	if action.Project != "" && action.Project != j.Project || (action.Recipient != "" && action.Recipient != root) || strings.TrimSpace(action.Body) == "" || len(action.Body) > 4096 {
		return fmt.Errorf("%w: task hold requires a reason and the current project", errWorkflow)
	}
	var phase, owner string
	var stopped int
	err := tx.QueryRow(`SELECT t.status,t.owner_id,p.stopped FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=? WHERE t.id=? AND p.id=?`, a.ID, j.Task, j.Project).Scan(&phase, &owner, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: task hold scope changed", errWorkflow)
	}
	if err != nil {
		return err
	}
	if owner != a.ID || stopped != 0 || (phase != "assigned" && phase != "review" && phase != "accepted") {
		return fmt.Errorf("%w: task hold scope changed", errWorkflow)
	}
	if action.TechnicalHold {
		if !j.Request.TechnicalHoldSelection || action.Recipient != "" {
			return fmt.Errorf("%w: technical hold classification unavailable", errWorkflow)
		}
		protected, err := poHasPrivateOperatorInput(tx, j, a)
		if err != nil {
			return err
		}
		if protected {
			return fmt.Errorf("%w: protected input cannot be classified as a technical hold", errWorkflow)
		}
	}
	if err := s.escalatePOHold(tx, j, a, phase, action.Body, true, action.Recipient == root); err != nil {
		return err
	}
	if action.TechnicalHold {
		_, err := tx.Exec(`INSERT INTO po_technical_holds(job_id) VALUES(?)`, j.ID)
		return err
	}
	return nil
}
