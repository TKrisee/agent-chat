package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const recoverQuotedHoldAnswer = "/assess-hold-answer"

type quotedHoldAnswer struct {
	approval, hold, project, task, po, goal, question, answer string
}

// Both card families name a specific hold revision. The delivered message
// and authenticated operator reply must still be the original durable pair.
func quotedHoldAnswerScope(tx *sql.Tx, question, answer string) (q quotedHoldAnswer, err error) {
	err = tx.QueryRow(`
 SELECT a.id,h.job_id,h.project_id,h.task_id,h.po_id,COALESCE(g.revision,''),ask.text,reply.text
 FROM approval_deliveries delivery
 JOIN approvals a ON a.id=delivery.approval_id AND a.requested_by='root' AND a.status='pending'
 LEFT JOIN root_hold_approvals formal ON formal.approval_id=a.id
 LEFT JOIN local_hold_operator_approvals info ON info.approval_id=a.id
 JOIN task_holds h ON h.job_id=COALESCE(formal.hold_job_id,info.hold_job_id) AND h.status='active'
   AND h.task_id=a.task_id AND h.project_id=a.project_id
 JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
 JOIN agents owner ON owner.id=h.po_id AND owner.project_id=h.project_id AND owner.role='po'
 JOIN tasks task ON task.id=h.task_id AND task.project_id=h.project_id AND task.owner_id=h.po_id AND task.status='blocked'
 LEFT JOIN project_goal_revisions g ON g.project_id=h.project_id
 JOIN messages ask ON ask.id=delivery.message_id AND ask.sender='root' AND ask.recipient='operator'
   AND ask.role='root' AND ask.room_id=? AND ask.project_id=h.project_id AND ask.task_id=h.task_id
 JOIN message_replies edge ON edge.parent_id=ask.id AND edge.message_id=?
 JOIN messages reply ON reply.id=edge.message_id AND reply.sender='operator' AND reply.recipient='root'
   AND reply.role='operator' AND reply.room_id=ask.room_id AND reply.seq>ask.seq
   AND reply.project_id IS NULL AND reply.task_id IS NULL
 WHERE ask.id=?
 AND NOT EXISTS(SELECT 1 FROM attachments f WHERE f.message_id=reply.id)
 AND NOT EXISTS(SELECT 1 FROM task_holds newer WHERE newer.task_id=h.task_id AND newer.rowid>h.rowid)
 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE
   (r.kind='task' AND r.id=h.task_id) OR (r.kind='agent' AND r.id=h.po_id)
   OR (r.kind='job' AND r.id=h.job_id) OR (r.kind='approval' AND r.id=a.id))
 `, directRoom(operator, root), answer, question).Scan(&q.approval, &q.hold, &q.project, &q.task, &q.po, &q.goal, &q.question, &q.answer)
	return q, err
}

func (q quotedHoldAnswer) evidence(question, answer string) string {
	return "Authenticated quoted answer for the current held task. The formal approval and hold remain separate and unchanged.\n\nRoot question (" + question + "):\n" + q.question + "\n\nOperator answer (" + answer + "):\n" + q.answer
}

func (s *Service) routeQuotedHoldAnswer(tx *sql.Tx, question, answer string, recover bool) (bool, bool, error) {
	var known bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM approval_deliveries d WHERE d.message_id=? AND
 (EXISTS(SELECT 1 FROM root_hold_approvals r WHERE r.approval_id=d.approval_id) OR
  EXISTS(SELECT 1 FROM local_hold_operator_approvals r WHERE r.approval_id=d.approval_id)))`, question).Scan(&known); err != nil || !known {
		return false, false, err
	}
	var prior string
	err := tx.QueryRow(`SELECT answer_id FROM quoted_hold_answer_assessments WHERE question_id=?`, question).Scan(&prior)
	if err == nil {
		if prior == answer || !recover {
			return true, false, nil
		}
		return true, false, fmt.Errorf("%w: this question already has an assessment answer", errConflict)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return true, false, err
	}
	q, err := quotedHoldAnswerScope(tx, question, answer)
	if errors.Is(err, sql.ErrNoRows) {
		if recover {
			return true, false, fmt.Errorf("%w: the quoted hold answer is unavailable or stale", errConflict)
		}
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if strings.TrimSpace(q.answer) == "" {
		return true, false, fmt.Errorf("%w: a quoted answer must contain text", errInvalid)
	}
	source := newID()
	evidence := q.evidence(question, answer)
	if err = addMessage(tx, source, "service", q.po, "system", evidence, q.project, q.task); err != nil {
		return true, false, err
	}
	job, err := s.insertLocalHoldAnswerAssessment(tx, source, q.po, q.project, q.task, evidence)
	if err != nil {
		return true, false, err
	}
	if _, err = tx.Exec(`INSERT INTO quoted_hold_answer_assessments(approval_id,question_id,answer_id,hold_job_id,goal_revision,source_id,job_id)
 VALUES(?,?,?,?,?,?,?)`, q.approval, question, answer, q.hold, q.goal, source, job); err != nil {
		return true, false, err
	}
	if err = finishEnqueueLocalHoldAnswer(tx, job, q.po, q.project, q.task); err != nil {
		return true, false, err
	}
	return true, true, nil
}

func (s *Service) quotedHoldAnswerCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	var question, answer, hold, goal, source, approval string
	err := tx.QueryRow(`SELECT question_id,answer_id,hold_job_id,goal_revision,source_id,approval_id FROM quoted_hold_answer_assessments WHERE job_id=? AND assessment_id IS NULL`, j.ID).
		Scan(&question, &answer, &hold, &goal, &source, &approval)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	q, err := quotedHoldAnswerScope(tx, question, answer)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if q.approval != approval || q.hold != hold || q.goal != goal || q.project != j.Project || q.task != j.Task || q.po != j.Agent || source != j.Source || len(j.Request.Context) != 1 {
		return true, false, nil
	}
	m := j.Request.Context[0]
	if m.ID != source || m.Sender != "service" || m.Role != "system" || m.Text != q.evidence(question, answer) || m.GroupRecipient != "" || len(m.Attachments) != 0 {
		return true, false, nil
	}
	fenced, err := localHoldAnswerAssessmentFenced(tx, j.Agent)
	return true, !fenced && err == nil, err
}

func quotedHoldAnswerRelayEvidence(q quotedHoldAnswer, question, answer, report, text string) string {
	return q.evidence(question, answer) + "\n\nProject-owner assessment (" + report + "):\n" + text
}

func (s *Service) enqueueQuotedHoldAnswerRelay(tx *sql.Tx, j job, report string) (bool, error) {
	var question, answer string
	err := tx.QueryRow(`SELECT question_id,answer_id FROM quoted_hold_answer_assessments
  WHERE job_id=? AND assessment_id IS NULL`, j.ID).Scan(&question, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	q, err := quotedHoldAnswerScope(tx, question, answer)
	if err != nil {
		return true, err
	}
	var reportText string
	if err = tx.QueryRow(`SELECT text FROM messages WHERE id=? AND sender=? AND recipient='root' AND role='po'
  AND project_id=? AND task_id=? AND room_id=?`, report, q.po, q.project, q.task, directRoom(q.po, root)).Scan(&reportText); err != nil {
		return true, err
	}
	if _, err = tx.Exec(`UPDATE quoted_hold_answer_assessments SET assessment_id=? WHERE job_id=? AND assessment_id IS NULL`, report, j.ID); err != nil {
		return true, err
	}
	if _, err = tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, report); err != nil {
		return true, err
	}
	source := newID()
	evidence := quotedHoldAnswerRelayEvidence(q, question, answer, report, reportText)
	if err = addMessage(tx, source, "service", root, "system", evidence, q.project, q.task); err != nil {
		return true, err
	}
	relay, err := s.insertLocalHoldAnswerAssessment(tx, source, root, q.project, q.task, evidence)
	if err != nil {
		return true, err
	}
	if _, err = tx.Exec(`INSERT INTO quoted_hold_answer_relays(assessment_job_id,source_id,job_id) VALUES(?,?,?)`, j.ID, source, relay); err != nil {
		return true, err
	}
	if err = finishEnqueueLocalHoldAnswer(tx, relay, root, q.project, q.task); err != nil {
		return true, err
	}
	return true, operatorRootNotice(tx, q.project, q.task, "The project owner completed an assessment of your answer. The hold remains active.")
}

func (s *Service) quotedHoldAnswerRelayCurrent(tx *sql.Tx, j job) (bool, error) {
	var question, answer, hold, goal, source, approval, report, reportText, po string
	err := tx.QueryRow(`SELECT a.question_id,a.answer_id,a.hold_job_id,a.goal_revision,r.source_id,a.approval_id,m.id,m.text,m.sender
  FROM quoted_hold_answer_relays r
  JOIN quoted_hold_answer_assessments a ON a.job_id=r.assessment_job_id
  JOIN jobs assessed ON assessed.id=a.job_id AND assessed.kind=?
    AND assessed.status='completed' AND COALESCE(assessed.diagnostic,'')=''
  JOIN messages m ON m.id=a.assessment_id AND m.sender=assessed.agent_id AND m.recipient='root' AND m.role='po'
    AND m.project_id=assessed.project_id AND m.task_id=assessed.task_id
  JOIN po_progress_notes progress ON progress.message_id=m.id
  WHERE r.job_id=? AND r.output_id IS NULL`, j.Kind, j.ID).
		Scan(&question, &answer, &hold, &goal, &source, &approval, &report, &reportText, &po)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	q, err := quotedHoldAnswerScope(tx, question, answer)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if q.approval != approval || q.hold != hold || q.goal != goal || q.project != j.Project || q.task != j.Task || q.po != po ||
		j.Source != source || j.Request.AgentID != root || j.Request.Role != "root" || len(j.Request.Context) != 1 {
		return false, nil
	}
	m := j.Request.Context[0]
	if m.ID != source || m.Sender != "service" || m.Role != "system" || m.Text != quotedHoldAnswerRelayEvidence(q, question, answer, report, reportText) ||
		m.GroupRecipient != "" || len(m.Attachments) != 0 {
		return false, nil
	}
	fenced, err := localHoldAnswerAssessmentFenced(tx, root)
	return !fenced && err == nil, err
}

func finishQuotedHoldAnswerRelay(tx *sql.Tx, j job, text string) error {
	output := newID()
	if err := addMessage(tx, output, root, operator, "root", text, j.Project, j.Task); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE quoted_hold_answer_relays SET output_id=? WHERE job_id=? AND output_id IS NULL`, output, j.ID)
	return err
}
