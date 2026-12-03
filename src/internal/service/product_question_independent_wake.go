package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

// The answer is a wake signal. The independently selected parent's original
// assignment, rather than the answer or the held parent's scope, governs work.
func (s *Service) wakeIndependentAfterProductAssessment(tx *sql.Tx, j job) error {
	current, err := independentProductAssessmentCurrent(tx, j.ID, j.Task, j.Project, j.Agent)
	if err != nil || !current {
		return err
	}
	_, err = tx.Exec(`INSERT INTO independent_parent_wakes(source_job_id,source_task_id,project_id,po_id,goal_revision,outcome)
		SELECT ?,?,p.id,p.po_id,r.revision,'pending'
		FROM projects p JOIN project_goals g ON g.project_id=p.id AND g.status='active'
		JOIN project_goal_revisions r ON r.project_id=p.id AND r.revision<>''
		WHERE p.id=? AND p.po_id=? AND p.stopped=0
		ON CONFLICT(source_job_id) DO NOTHING`, j.ID, j.Task, j.Project, j.Agent)
	if err != nil {
		return err
	}
	return s.tryDispatchIndependentParent(tx, j.ID)
}

func independentProductAssessmentCurrent(tx *sql.Tx, assessment, parent, project, po string) (bool, error) {
	var report string
	err := tx.QueryRow(`SELECT q.report_id
		FROM po_product_questions q
		JOIN jobs assessed ON assessed.id=q.assessment_job_id AND assessed.task_id=q.parent_id
		JOIN tasks source ON source.id=q.parent_id AND source.project_id=assessed.project_id AND source.status='blocked'
		JOIN messages original ON original.id=q.po_message_id AND original.sender=assessed.agent_id
		 AND original.recipient='root' AND original.role='po' AND original.project_id=source.project_id AND original.task_id=source.id
		JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator'
		 AND shown.role='root' AND shown.room_id='dm:operator:root' AND shown.project_id=source.project_id AND shown.task_id=source.id
		JOIN message_replies edge ON edge.parent_id=shown.id AND edge.message_id=q.answer_id
		JOIN messages answer ON answer.id=edge.message_id AND answer.sender='operator' AND answer.recipient='root'
		 AND answer.role='operator' AND answer.room_id=shown.room_id AND answer.seq>shown.seq
		JOIN messages checked ON checked.id=q.assessment_id AND checked.sender=assessed.agent_id AND checked.recipient='root'
		 AND checked.role='po' AND checked.task_id=source.id AND checked.project_id=source.project_id
		JOIN message_replies receipt ON receipt.message_id=checked.id AND receipt.parent_id=original.id
		WHERE assessed.id=? AND assessed.project_id=? AND assessed.agent_id=? AND source.id=?
		 AND assessed.kind=? AND assessed.status='completed' AND COALESCE(assessed.diagnostic,'')=''
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=assessed.id)`,
		assessment, project, po, parent, runtimeapi.LocalHoldAnswerAssessmentKind).Scan(&report)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, current, err := productAnswerReceiptFor(tx, parent, project, po, report)
	return current, err
}
