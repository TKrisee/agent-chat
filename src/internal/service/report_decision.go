package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func hasPOReportDecision(result runtimeapi.Result) bool {
	return len(result.Actions) == 2 && result.Actions[0].Type == "report" && result.Actions[1].Type == "request_approval"
}

func extractPOReportDecision(tx *sql.Tx, j job, result runtimeapi.Result) (job, runtimeapi.Result, error) {
	if !hasPOReportDecision(result) {
		return j, result, nil
	}
	var parentOwned bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id
		WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status IN ('assigned','accepted')
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id))`, j.Task, j.Project, j.Agent).Scan(&parentOwned)
	if err != nil {
		return j, result, err
	}
	if !parentOwned {
		return j, result, workItemPlanning("a report can ask an operator decision only when reporting the exact project parent")
	}
	action := result.Actions[1]
	plain := action
	plain.RetainedCheckout = nil
	if action.RetainedCheckout != nil && !j.Request.RetainedCheckoutApproval {
		return j, result, workItemPlanning("this project report was not offered a typed retained checkout request")
	}
	if err := validateReportDecisionAction(j.Project, plain); err != nil {
		return j, result, workItemPlanning(err.Error())
	}
	j.reportDecision = &action
	result.Actions = result.Actions[:1]
	return j, result, nil
}

func (s *Service) createPOReportDecision(tx *sql.Tx, j job, report string, action runtimeapi.Action) error {
	if scope := action.RetainedCheckout; scope != nil {
		action.Body += fmt.Sprintf("\n\nRetained checkout: %q.\nRegistered worker: %s.\nAccepted report: %s.\nSource work: %s.\nOne offline, workspace-only operation. No extra writable locations, network access, signing or publication.", scope.RelativePath, scope.Worker, scope.AcceptedReport, scope.SourceJob)
	}
	if len(action.Title) > 250 || len(action.Body) > 64*1024 {
		return workItemPlanning("project report decision exceeds the approval size limits")
	}
	id := newID()
	if _, err := tx.Exec(`INSERT INTO approvals VALUES (?,?,?,?,?,?,'pending')`, id, j.Project, j.Task, root, action.Title, action.Body); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO project_report_decisions(approval_id,report_message_id) VALUES(?,?)`, id, report); err != nil {
		return err
	}
	if scope := action.RetainedCheckout; scope != nil {
		if err := s.freezeRetainedCheckout(tx, id, j.Project, j.Agent, j.Task, *scope); err != nil {
			return err
		}
	}
	return deliverRootApproval(tx, id, j.Project, j.Task, action.Title, action.Body, nil)
}

func (s *Service) relayReportDecisionAnswer(tx *sql.Tx, approval, decision, project, task, text string) (bool, error) {
	var report, po, sourceText, contextualProject, contextualTask string
	err := tx.QueryRow(`SELECT m.id,m.sender,m.text,m.project_id,m.task_id
		FROM project_report_decisions decision
		JOIN approvals a ON a.id=decision.approval_id AND a.requested_by='root' AND a.status IN ('approved','denied')
		JOIN messages m ON m.id=decision.report_message_id AND m.role='po' AND m.recipient='root'
		LEFT JOIN legacy_report_decision_links legacy ON legacy.approval_id=decision.approval_id
		WHERE decision.approval_id=? AND decision.decision_message_id IS NULL
		AND ((m.project_id=? AND m.task_id=?) OR (legacy.approval_id IS NOT NULL AND ?='' AND ?='' AND a.project_id IS NULL AND a.task_id IS NULL))`,
		approval, project, task, project, task).Scan(&report, &po, &sourceText, &contextualProject, &contextualTask)
	if errors.Is(err, sql.ErrNoRows) {
		var bound bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM project_report_decisions WHERE approval_id=?)", approval).Scan(&bound); err != nil || !bound {
			return bound, err
		}
		return true, operatorRootNotice(tx, project, task, "Your answer was recorded. Its original project report is unavailable for assessment.")
	}
	if err != nil {
		return true, err
	}
	project, task = contextualProject, contextualTask
	if err := verifyProjectReportSource(tx, job{Source: report, Project: project, Task: task}); err != nil {
		if errors.Is(err, errWorkflow) {
			return true, operatorRootNotice(tx, project, task, "Your answer was recorded. The original report owner is no longer available for this decision.")
		}
		return true, err
	}
	owner, err := getAgent(tx, po)
	if err != nil {
		return true, err
	}
	source := newID()
	if err := addMessage(tx, source, operator, po, "operator", text, project, task); err != nil {
		return true, err
	}
	if _, err := tx.Exec(`UPDATE project_report_decisions SET decision_message_id=?,owner_message_id=? WHERE approval_id=? AND decision_message_id IS NULL`, decision, source, approval); err != nil {
		return true, err
	}
	if handled, err := s.activateRetainedCheckout(tx, approval); handled || err != nil {
		return true, err
	}
	req := runtimeapi.Request{
		ID: newID(), AgentID: po, ProjectID: project, TaskID: task, Role: "po", Kind: runtimeapi.ProjectReportDecisionAssessmentKind,
		Workspace: s.workspace("_root"), Model: owner.Model, Effort: owner.Effort,
		Context: []runtimeapi.Message{
			{ID: report, Sender: po, Role: "po", Text: sourceText},
			{ID: source, Sender: operator, Role: "operator", Text: text},
		},
		Instructions: "Assess only the accepted report and the exact operator decision below. Return a short private explanation of the next supported step and who owns it. If host access or separate app authorization is required, identify that boundary. Do not execute anything, use tools, release any hold, assign work, or claim that this decision granted host permissions. Return text only.",
	}
	if owner.Provider != "" {
		req.Provider, req.ProviderID, req.ProviderPort = "agentchat-local", owner.Provider, owner.ProviderPort
	}
	return true, insertQueuedJob(tx, req, source)
}

func (s *Service) applyReportDecisionAssessment(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if strings.TrimSpace(result.Text) == "" || len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0 {
		return fmt.Errorf("%w: report decision assessment requires private text only", errWorkflow)
	}
	if err := reportDecisionAssessmentCurrent(tx, j); err != nil {
		return err
	}
	return operatorRootNotice(tx, j.Project, j.Task, result.Text)
}

func reportDecisionAssessmentCurrent(tx *sql.Tx, j job) error {
	var report string
	err := tx.QueryRow(`SELECT m.id FROM project_report_decisions d JOIN approvals a ON a.id=d.approval_id
		JOIN messages m ON m.id=d.report_message_id AND m.sender=? AND m.project_id=? AND m.task_id=?
		JOIN projects current ON current.id=m.project_id AND current.po_id=m.sender AND current.stopped=0
		JOIN messages decision ON decision.id=d.decision_message_id AND decision.sender='operator' AND decision.recipient='root'
		 AND decision.role='operator' AND decision.room_id='dm:operator:root'
		LEFT JOIN legacy_report_decision_links legacy ON legacy.approval_id=d.approval_id
		JOIN messages owner_delivery ON owner_delivery.id=d.owner_message_id AND owner_delivery.sender='operator' AND owner_delivery.role='operator'
		 AND owner_delivery.recipient=m.sender AND owner_delivery.room_id=? AND owner_delivery.text=decision.text
		 AND owner_delivery.project_id=m.project_id AND owner_delivery.task_id=m.task_id
		WHERE d.owner_message_id=? AND a.status IN ('approved','denied') AND a.requested_by='root'
		 AND ((legacy.approval_id IS NULL AND a.project_id=m.project_id AND a.task_id=m.task_id)
	      OR (legacy.approval_id IS NOT NULL AND a.project_id IS NULL AND a.task_id IS NULL
	       AND EXISTS(SELECT 1 FROM detached_root_decision_receipts r WHERE r.approval_id=a.id AND r.decision_message_id=decision.id)))`, j.Agent, j.Project, j.Task, directRoom(operator, j.Agent), j.Source).Scan(&report)
	if errors.Is(err, sql.ErrNoRows) {
		report, err = verifyProjectReportChoiceAssessment(tx, j)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: report decision assessment source unavailable", errWorkflow)
	}
	if err != nil {
		return err
	}
	if err := verifyProjectReportSource(tx, job{Source: report, Project: j.Project, Task: j.Task}); err != nil {
		return err
	}
	owner, err := acceptedFeedbackProvider(tx, j.Agent)
	if err != nil {
		return err
	}
	if !acceptedFeedbackProviderMatches(j.Request, owner) {
		return fmt.Errorf("%w: the report decision assessment model route changed", errWorkflow)
	}
	return nil
}
