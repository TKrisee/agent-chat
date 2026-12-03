package service

import (
	"database/sql"
	"errors"
	"fmt"

	"agentchat/src/internal/runtimeapi"
)

// Local-hold visibility notices carry only service-owned identifiers. Hold
// reasons and assessments stay in the project owner's private task context.

const genericBlockedNotice = "A task could not continue and needs attention."

// The group gets only facts about the pause. A title can be reused there
// only when the exact task already shared that title in the project room.
func poFollowupPauseNotice(tx *sql.Tx, j job, po agent, rootQueued bool) error {
	protected, err := poHasPrivateOperatorInput(tx, j, po)
	if err != nil {
		return err
	}
	var title string
	var decision, publicTitle bool
	err = tx.QueryRow(`SELECT t.title,
        EXISTS(SELECT 1 FROM po_decision_assignments d WHERE d.task_id=t.id),
        EXISTS(SELECT 1 FROM messages m WHERE m.task_id=t.id AND m.project_id=t.project_id
          AND m.room_id=? AND m.recipient=m.room_id AND instr(m.text,t.title)>0
          AND ((m.sender='operator' AND m.role='operator') OR `+groupMemberSender+`))
        FROM tasks t WHERE t.id=? AND t.project_id=? AND t.owner_id=?`,
		groupPrefix+j.Project, j.Task, j.Project, po.ID).Scan(&title, &decision, &publicTitle)
	if err != nil {
		return err
	}

	what := "a task"
	if decision {
		what = "a decision check"
	}
	if publicTitle && !protected {
		what = snapshotQuote(title, 160)
	}
	detail := fmt.Sprintf("The project owner's automatic follow-ups ended, so %s is paused. Any recorded work is still saved.", what)
	switch {
	case rootQueued:
		detail += " Root has a follow-up queued."
	case publicTitle && !protected:
		detail += " See the task in the work panel."
	default:
		private := fmt.Sprintf("The project owner's automatic follow-ups ended for %s. The task is paused and its work is still recorded. No Root follow-up was scheduled.", snapshotQuote(title, 160))
		if err := operatorRootNotice(tx, j.Project, j.Task, private); err != nil {
			return err
		}
		detail += " See the private notice in your Root conversation."
	}
	return workflowNotice(tx, j.Project, "blocked:"+j.ID, detail)
}

// recordHoldSupervisionNoAction makes a clean zero-action local hold
// supervision visible once per hold. It schedules nothing and changes no state.
func recordHoldSupervisionNoAction(tx *sql.Tx, j job, result runtimeapi.Result) error {
	if j.Agent != root || j.Kind != "task_blocked" || j.Project == "" || len(result.Actions) != 0 {
		return nil
	}
	var hold, task string
	err := tx.QueryRow(`SELECT h.job_id,h.task_id FROM task_local_supervisions x
	 JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active'
	 JOIN task_local_holds l ON l.job_id=h.job_id
	 WHERE x.source_id=? AND x.recovery_task_id IS NULL AND h.project_id=?
	 AND NOT EXISTS(SELECT 1 FROM local_hold_investigations i WHERE i.supervisor_source_id=x.source_id)`, j.Source, j.Project).Scan(&hold, &task)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return workflowNotice(tx, j.Project, "hold-supervision-noop:"+hold, fmt.Sprintf("Root reviewed the local hold on task %s and did not select a recovery. The hold stays with the current project owner.", task))
}

// blockedNoticeText names the local hold when a linked recovery task stops.
// The notice key is unchanged, so legacy hold reconstruction is unaffected.
func blockedNoticeText(tx *sql.Tx, task string) (string, error) {
	var held string
	err := tx.QueryRow(`SELECT h.task_id FROM task_local_supervisions x
	 JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active'
	 JOIN task_local_holds l ON l.job_id=h.job_id
	 WHERE x.recovery_task_id=?`, task).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return genericBlockedNotice, nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Recovery task %s for the local hold on task %s could not continue. The hold stays with the current project owner; no automatic follow-up is scheduled.", task, held), nil
}

// recordHoldInvestigationStopped makes a failed or uncertain hold assessment
// or technical hold review visible; the held task's status is left unchanged.
func recordHoldInvestigationStopped(tx *sql.Tx, project, id, source string) error {
	var task string
	var review bool
	err := tx.QueryRow(`SELECT h.task_id,0 FROM local_hold_investigations i
	 JOIN task_holds h ON h.job_id=i.hold_job_id AND h.status='active'
	 WHERE i.source_id=? AND h.project_id=?
	 UNION ALL SELECT h.task_id,1 FROM po_technical_hold_reviews x
	 JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active'
	 WHERE x.source_id=? AND h.project_id=? LIMIT 1`, source, project, source, project).Scan(&task, &review)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	text := "The project owner's assessment of the local hold on task %s did not complete. The hold stays with the current project owner; no automatic follow-up is scheduled."
	if review {
		text = "The project owner's review of new evidence for the technical hold on task %s did not complete. The hold stays with the current project owner; no automatic follow-up is scheduled."
	}
	return workflowNotice(tx, project, "hold-investigation-stopped:"+id, fmt.Sprintf(text, task))
}

// recordTechnicalHoldKept makes a clean keep-hold decision on new evidence
// visible once per review. It schedules nothing and changes no state.
func recordTechnicalHoldKept(tx *sql.Tx, j job, result runtimeapi.Result) error {
	if j.Kind != "po_hold_investigation" || j.Project == "" || len(result.Actions) != 0 {
		return nil
	}
	var task string
	err := tx.QueryRow(`SELECT h.task_id FROM po_technical_hold_reviews x
	 JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active' AND h.po_id=?
	 WHERE x.source_id=? AND h.task_id=? AND h.project_id=?`, j.Agent, j.Source, j.Task, j.Project).Scan(&task)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return workflowNotice(tx, j.Project, "technical-hold-kept:"+j.Source, fmt.Sprintf("The project owner reviewed new evidence for the technical hold on task %s and kept the hold. The hold stays with the current project owner; no automatic review is scheduled.", task))
}
