package service

import (
	"database/sql"
	"errors"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func (s *Service) requestProjectReportChoice(tx *sql.Tx, j job, summary string, action runtimeapi.Action) error {
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	if err := s.relayProjectReport(tx, manager, j, summary, nil); err != nil {
		return err
	}
	card := newID()
	if err := addMessage(tx, card, root, operator, "root", strings.TrimSpace(action.Title)+"\n\n"+strings.TrimSpace(action.Body), j.Project, j.Task); err != nil {
		return err
	}
	if err := persistProductChoice(tx, card, card, action.ProductChoice); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO project_report_choices(report_message_id,card_message_id) VALUES(?,?)", j.Source, card)
	return err
}

// The one private PO receipt is coupled to the ordinary choice submission
// transaction. Informational selections never enter approval activation.
func (s *Service) relayProjectReportChoiceAnswer(tx *sql.Tx, card, answer, project, task string) (bool, error) {
	var report, po, sourceText, question, exactAnswer string
	err := tx.QueryRow(`SELECT report.id,report.sender,report.text,shown.text,answer.text
		FROM project_report_choices binding
		JOIN messages report ON report.id=binding.report_message_id
		JOIN product_choice_cards choice ON choice.origin_id=binding.card_message_id AND choice.message_id=choice.origin_id
		JOIN messages shown ON shown.id=choice.message_id AND shown.sender='root' AND shown.recipient='operator'
		JOIN messages answer ON answer.id=choice.answer_id AND answer.sender='operator' AND answer.recipient='root'
		   AND answer.role='operator' AND answer.room_id='dm:operator:root'
		JOIN message_replies edge ON edge.message_id=answer.id AND edge.parent_id=shown.id
		WHERE shown.id=? AND answer.id=? AND shown.project_id=? AND shown.task_id=?
		   AND answer.project_id=shown.project_id AND answer.task_id=shown.task_id AND binding.owner_message_id IS NULL`,
		card, answer, project, task).Scan(&report, &po, &sourceText, &question, &exactAnswer)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if err := verifyProjectReportSource(tx, job{Source: report, Project: project, Task: task}); err != nil {
		if errors.Is(err, errWorkflow) {
			return true, operatorRootNotice(tx, project, task, "Your choice was recorded. The accepted report's original project owner is no longer available to assess it.")
		}
		return true, err
	}
	owner, err := acceptedFeedbackProvider(tx, po)
	if err != nil {
		if errors.Is(err, errWorkflow) {
			return true, operatorRootNotice(tx, project, task, "Your choice was recorded. The report owner's configured model route is unavailable for assessment.")
		}
		return true, err
	}
	delivery := newID()
	if err := addMessage(tx, delivery, operator, po, "operator", exactAnswer, project, task); err != nil {
		return true, err
	}
	if _, err := tx.Exec("UPDATE project_report_choices SET owner_message_id=? WHERE card_message_id=? AND owner_message_id IS NULL", delivery, card); err != nil {
		return true, err
	}
	req := runtimeapi.Request{
		ID: newID(), AgentID: po, ProjectID: project, TaskID: task, Role: "po", Kind: runtimeapi.ProjectReportDecisionAssessmentKind,
		Workspace: s.workspace("_root"), Model: owner.Model, Effort: owner.Effort,
		Context: []runtimeapi.Message{
			{ID: report, Sender: po, Role: "po", Text: sourceText},
			{ID: card, Sender: root, Role: "root", Text: question},
			{ID: delivery, Sender: operator, Role: "operator", Text: exactAnswer},
		},
		Instructions: "Assess only the accepted report, its exact informational question and the recorded operator selection and note. Give Root a concise explanation of what the selection means. It grants no execution authority. Return text only, with no tools, files, assignments, execution, or hold changes.",
	}
	if owner.Provider != "" {
		req.Provider, req.ProviderID, req.ProviderPort = "agentchat-local", owner.Provider, owner.ProviderPort
	}
	return true, insertQueuedJob(tx, req, delivery)
}

func verifyProjectReportChoiceAssessment(tx *sql.Tx, j job) (string, error) {
	var report, card, sourceText, question, answerText string
	err := tx.QueryRow(`SELECT m.id,shown.id,m.text,shown.text,answer.text FROM project_report_choices binding
		JOIN messages m ON m.id=binding.report_message_id AND m.sender=? AND m.project_id=? AND m.task_id=?
		JOIN projects p ON p.id=m.project_id AND p.po_id=m.sender AND p.stopped=0
		JOIN product_choice_cards choice ON choice.origin_id=binding.card_message_id AND choice.message_id=choice.origin_id
		JOIN messages shown ON shown.id=choice.message_id AND shown.sender='root' AND shown.recipient='operator'
		  AND shown.role='root' AND shown.room_id='dm:operator:root' AND shown.project_id=m.project_id AND shown.task_id=m.task_id
		JOIN messages answer ON answer.id=choice.answer_id AND answer.sender='operator' AND answer.recipient='root'
		  AND answer.role='operator' AND answer.room_id=shown.room_id AND answer.project_id=m.project_id AND answer.task_id=m.task_id
		JOIN message_replies edge ON edge.message_id=answer.id AND edge.parent_id=shown.id
		JOIN messages delivery ON delivery.id=binding.owner_message_id AND delivery.sender='operator'
		  AND delivery.role='operator' AND delivery.recipient=m.sender AND delivery.room_id=? AND delivery.text=answer.text
		  AND delivery.project_id=m.project_id AND delivery.task_id=m.task_id
		WHERE delivery.id=?`, j.Agent, j.Project, j.Task, directRoom(operator, j.Agent), j.Source).
		Scan(&report, &card, &sourceText, &question, &answerText)
	if err != nil {
		return "", err
	}
	ctx := j.Request.Context
	if len(ctx) != 3 || ctx[0].ID != report || ctx[0].Text != sourceText ||
		ctx[1].ID != card || ctx[1].Text != question || ctx[2].ID != j.Source || ctx[2].Text != answerText {
		return "", workItemPlanning("the recorded report choice and assessment context no longer match")
	}
	return report, nil
}
