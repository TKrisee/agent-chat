package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func (s *Service) enqueueLocalHoldAnswerAssessment(tx *sql.Tx, approval, source, po, project, task, text string) error {
	jobID, err := s.insertLocalHoldAnswerAssessment(tx, source, po, project, task, text)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO local_hold_answer_assessments(approval_id,answer_id,job_id) VALUES(?,?,?)`, approval, source, jobID); err != nil {
		return err
	}
	return finishEnqueueLocalHoldAnswer(tx, jobID, po, project, task)
}

func finishEnqueueLocalHoldAnswer(tx *sql.Tx, id, po, project, task string) error {
	fenced, err := localHoldAnswerAssessmentFenced(tx, po)
	if err != nil || !fenced {
		return err
	}
	return settleFencedLocalHoldAnswer(tx, job{ID: id, Agent: po, Project: project, Task: task})
}

func (s *Service) insertLocalHoldAnswerAssessment(tx *sql.Tx, source, actor, project, task, text string, instructions ...string) (string, error) {
	return s.insertLocalHoldAnswerAssessmentWithEvidence(tx, source, actor, project, task, text, nil, instructions...)
}

func (s *Service) insertLocalHoldAnswerAssessmentWithEvidence(tx *sql.Tx, source, actor, project, task, text string, evidence []runtimeapi.AttachmentRef, instructions ...string) (string, error) {
	owner, err := getAgent(tx, actor)
	if err != nil {
		return "", err
	}
	req := runtimeapi.Request{
		ID: newID(), AgentID: actor, Role: owner.Role, ProjectID: project, TaskID: task,
		Kind: runtimeapi.LocalHoldAnswerAssessmentKind, Workspace: s.workspace("_hold_answer_assessment"),
		Model: owner.Model, Effort: owner.Effort,
		Context:      []runtimeapi.Message{{ID: source, Sender: "service", Role: "system", Text: text}},
		Instructions: "Assess only the pinned Root question and exact operator answer for this held task. Record what the answer concretely supplies, what it leaves unresolved, and the next step that would fit existing authority, if any. When authority or evidence is still missing, identify the exact prerequisite. Treat a denial as preserving its constraint. An answer to this informational question never releases the hold or authorizes task work. Any hold release requires its own valid basis. Return substantive text for Root in the private project-owner room. Summarize the scope and prerequisite without reproducing the operator's private note. Do not use tools, contact anyone, attach files, dispatch work, or propose actions.",
	}
	if len(evidence) != 0 {
		req.ProductAnswerEvidence = true
		req.Context[0].Attachments = evidence
	}
	if actor == root {
		req.Instructions = "Relay only the recorded project-owner assessment of this quoted answer to the operator. Distinguish the authorization explicitly provided, any unmet prerequisite and the current held state. Do not copy private PO wording unnecessarily. Return substantive text only. Do not use tools, contact anyone, attach files, dispatch work, propose actions or change the hold."
	}

	if len(instructions) == 1 {
		req.Instructions = instructions[0]
	}

	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
	 VALUES(?,?,?,?,?,?,'pending',?,?)`, req.ID, actor, project, task, source, req.Kind, body, now()); err != nil {
		return "", err
	}
	return req.ID, nil
}

func (s *Service) localHoldAnswerAssessmentCurrent(tx *sql.Tx, j job) (bool, error) {
	if j.Agent == root {
		if bound, current, err := s.rootHoldEvidenceCurrent(tx, j); bound || err != nil {
			return current, err
		}
		return s.quotedHoldAnswerRelayCurrent(tx, j)
	}
	if bound, current, err := s.productQuestionAssessmentCurrent(tx, j); bound || err != nil {
		return current, err
	}
	if bound, current, err := s.quotedHoldAnswerCurrent(tx, j); bound || err != nil {
		return current, err
	}
	var hold, answer, text string
	err := tx.QueryRow(`SELECT h.job_id,m.id,m.text FROM local_hold_answer_assessments x
	 JOIN local_hold_operator_approvals b ON b.approval_id=x.approval_id
	 JOIN approvals a ON a.id=b.approval_id AND a.requested_by='root' AND a.status IN ('approved','denied')
	 JOIN task_holds h ON h.job_id=b.hold_job_id AND h.status='active' AND h.project_id=a.project_id AND h.task_id=a.task_id
	 JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
	 JOIN agents owner ON owner.id=h.po_id AND owner.project_id=h.project_id AND owner.role='po'
	 JOIN messages m ON m.id=x.answer_id AND m.project_id=h.project_id AND m.task_id=h.task_id
	   AND m.sender='service' AND m.recipient=h.po_id AND m.role='system' AND m.room_id=?
	 JOIN direct_root_assignments d ON d.task_id=COALESCE((SELECT parent_task_id FROM po_work_items WHERE child_task_id=h.task_id),h.task_id)
	   AND d.project_id=h.project_id AND d.po_id=h.po_id AND d.assignment_id=h.assignment_id
	 JOIN task_origins o ON o.task_id=d.task_id AND o.message_id=d.origin_id
	 WHERE x.job_id=? AND m.id=? AND h.task_id=? AND h.project_id=? AND h.po_id=? AND x.assessment_id IS NULL
	 AND COALESCE((SELECT status FROM project_goals WHERE project_id=h.project_id),'')=d.goal_status
	 AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=h.project_id),'')=d.goal_revision
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (h.task_id,d.task_id))
	   OR (r.kind='agent' AND r.id=h.po_id) OR (r.kind='job' AND r.id IN (h.job_id,d.root_job_id)))`,
		directRoom("service", j.Agent), j.ID, j.Source, j.Task, j.Project, j.Agent).Scan(&hold, &answer, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(j.Request.Context) != 1 {
		return false, nil
	}
	m := j.Request.Context[0]
	if m.ID != answer || m.Sender != "service" || m.Role != "system" || m.Text != text || m.GroupRecipient != "" || len(m.Attachments) != 0 {
		return false, nil
	}
	h, active, err := s.activeTaskHold(tx, j.Task)
	if err != nil || !active || h.legacy || h.job != hold {
		return false, err
	}
	fenced, err := localHoldAnswerAssessmentFenced(tx, j.Agent)
	return !fenced && err == nil, err
}

func (s *Service) applyLocalHoldAnswerAssessment(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	current, err := s.localHoldAnswerAssessmentCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current || len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0 || strings.TrimSpace(result.Text) == "" {
		return fmt.Errorf("%w: local hold answer assessment is stale or outside its allowed result", errWorkflow)
	}
	if j.Agent == root {
		if bound, err := recordRootHoldEvidenceAssessment(tx, j, result.Text); bound || err != nil {
			return err
		}
		return finishQuotedHoldAnswerRelay(tx, j, result.Text)
	}

	if bound, err := recordProductQuestionAssessment(tx, j, result.Text); bound || err != nil {
		return err
	}
	output := newID()
	if err = addMessage(tx, output, j.Agent, root, "po", result.Text, j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE local_hold_answer_assessments SET assessment_id=? WHERE job_id=? AND assessment_id IS NULL`, output, j.ID); err != nil {
		return err
	}
	routed, err := s.enqueueQuotedHoldAnswerRelay(tx, j, output)
	if routed || err != nil {
		return err
	}

	return operatorRootNotice(tx, j.Project, j.Task,
		"The project owner sent Root an assessment of your answer. The hold remains active. Release requires a separate valid basis.")
}
