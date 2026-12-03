package service

import (
	"database/sql"

	"agentchat/src/internal/runtimeapi"
)

// localHoldReadOnlyJob uses the job alias other. The ledger, role and original
// hold must all match before a job can be excluded from a substantive fence.
const localHoldReadOnlyJob = `(
	EXISTS(SELECT 1 FROM local_hold_decision_reviews r JOIN task_holds h ON h.job_id=r.hold_job_id
		WHERE r.job_id=other.id AND h.task_id=other.task_id AND h.project_id=other.project_id
		AND other.agent_id='root' AND other.kind='` + runtimeapi.LocalHoldDecisionReviewKind + `')
	OR EXISTS(SELECT 1 FROM local_hold_answer_assessments a JOIN local_hold_operator_approvals b ON b.approval_id=a.approval_id
		JOIN task_holds h ON h.job_id=b.hold_job_id
		WHERE a.job_id=other.id AND h.task_id=other.task_id AND h.project_id=other.project_id
		AND h.po_id=other.agent_id AND other.kind='` + runtimeapi.LocalHoldAnswerAssessmentKind + `')
	OR EXISTS(SELECT 1 FROM quoted_hold_answer_assessments a JOIN task_holds h ON h.job_id=a.hold_job_id
		WHERE a.job_id=other.id AND a.source_id=other.source_id AND h.task_id=other.task_id AND h.project_id=other.project_id
		AND h.po_id=other.agent_id AND other.kind='` + runtimeapi.LocalHoldAnswerAssessmentKind + `')
	OR EXISTS(SELECT 1 FROM quoted_hold_answer_relays relay JOIN quoted_hold_answer_assessments a ON a.job_id=relay.assessment_job_id
		JOIN task_holds h ON h.job_id=a.hold_job_id
		WHERE relay.job_id=other.id AND relay.source_id=other.source_id AND h.task_id=other.task_id AND h.project_id=other.project_id
		AND other.agent_id='root' AND other.kind='` + runtimeapi.LocalHoldAnswerAssessmentKind + `')
	OR EXISTS(SELECT 1 FROM root_hold_evidence_assessments r JOIN task_holds h ON h.job_id=r.hold_job_id
		WHERE r.job_id=other.id AND r.source_id=other.source_id AND h.task_id=other.task_id AND h.project_id=other.project_id
		AND other.agent_id='root' AND other.kind='` + runtimeapi.LocalHoldAnswerAssessmentKind + `')
	OR EXISTS(SELECT 1 ` + snapshotStaffingBinding + `))`

// localHoldReadOnlyUncertain uses the job alias other. An interrupted
// informational job stays truthfully uncertain but never fences substantive
// work; in-flight informational jobs still count where a fence counts them.
const localHoldReadOnlyUncertain = `(other.status='uncertain' AND ` + localHoldReadOnlyJob + `)`

func localHoldAnswerAssessmentFenced(tx *sql.Tx, po string) (bool, error) {
	var fenced bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs other
		WHERE other.agent_id=? AND other.status='uncertain' AND NOT `+localHoldReadOnlyJob+`)`, po).Scan(&fenced)
	return fenced, err
}

func settleFencedLocalHoldAnswer(tx *sql.Tx, j job) error {
	if _, err := tx.Exec(`UPDATE jobs SET status='completed',
		diagnostic='A separate uncertain job fences the project owner; the answer assessment did not run.'
		WHERE id=? AND status='pending'`, j.ID); err != nil {
		return err
	}
	return operatorRootNotice(tx, j.Project, j.Task,
		"The project owner’s answer assessment did not run because a separate uncertain job still fences that owner. Your answer is saved and the hold is unchanged.")
}

// Once the hold has been separately resolved, pending informational jobs
// cannot produce a current answer. An in-flight job still revalidates at apply.
func settlePendingLocalHoldReadOnlyJobs(tx *sql.Tx, project, task string) error {
	res, err := tx.Exec(`UPDATE jobs AS other SET status='completed',
		diagnostic='Task or hold changed before this informational turn started.'
		WHERE other.project_id=? AND other.task_id=? AND other.status='pending' AND `+localHoldReadOnlyJob, project, task)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return operatorRootNotice(tx, project, task,
		"The task or hold changed before its pending informational review could start.")
}
