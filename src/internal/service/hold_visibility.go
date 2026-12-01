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
	return workflowNotice(tx, j.Project, "hold-supervision-noop:"+hold, fmt.Sprintf("Root reviewed the local hold on task %s and did not select a recovery. The hold stays with the current project owner; no automatic review is scheduled.", task))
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
// visible; the held task's status is left unchanged.
func recordHoldInvestigationStopped(tx *sql.Tx, project, id, source string) error {
	var task string
	err := tx.QueryRow(`SELECT h.task_id FROM local_hold_investigations i
	 JOIN task_holds h ON h.job_id=i.hold_job_id AND h.status='active'
	 WHERE i.source_id=? AND h.project_id=?`, source, project).Scan(&task)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return workflowNotice(tx, project, "hold-investigation-stopped:"+id, fmt.Sprintf("The project owner's assessment of the local hold on task %s did not complete. The hold stays with the current project owner; no automatic follow-up is scheduled.", task))
}
