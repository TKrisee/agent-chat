package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"agentchat/src/internal/runtimeapi"
)

const pendingTrackedProductReason = "assess the product answer before dispatching work on its exact tracked issue"

// The saved action records the PO's explicit attestation. This returns only
// the report whose issue-wide check may be skipped. All input and dependency
// checks still run independently in queuePOWorkItem.
func productIndependenceForPlanRow(tx *sql.Tx, j job, action runtimeapi.Action, predecessor reconsiderationRow) (string, error) {
	report := action.IndependentProductReportID
	if report == "" {
		return "", nil
	}
	if action.ReuseWorkspaceJob != "" {
		return "", workItemPlanning("a product independence attestation cannot inherit a prior workspace or its references")
	}
	issue := issueRoleFor(action)
	var questionJob string
	err := tx.QueryRow(`SELECT COALESCE(origin.job_id,'') FROM po_product_questions q
		JOIN messages m ON m.id=q.po_message_id AND m.sender=? AND m.role='po' AND m.task_id=q.parent_id AND m.project_id=?
		JOIN accepted_task_reports a ON a.message_id=q.report_id
		JOIN project_tracked_issue_work w ON w.child_task_id=a.task_id AND w.project_id=m.project_id
		LEFT JOIN po_product_question_origins origin ON origin.question_id=q.po_message_id
		WHERE q.parent_id=? AND q.report_id=? AND q.assessment_id IS NULL
		AND w.source=? AND w.issue_id=? AND w.work_role<>?`,
		j.Agent, j.Project, j.Task, report, issue.source, issue.issue, issue.role).Scan(&questionJob)
	if errors.Is(err, sql.ErrNoRows) || issue.role == "" {
		return "", workItemPlanning("product independence requires the exact open question and a distinct tracked role")
	}
	if err != nil {
		return "", err
	}
	if predecessor.plan == "" {
		if questionJob != j.ID {
			return "", workItemPlanning("a prior question requires the exact offered blocked predecessor row")
		}
		return report, nil
	}
	var sourceIndex int
	var payload []byte
	err = tx.QueryRow(`SELECT r.source_index,old.result FROM po_assignment_plan_rows r
		JOIN po_assignment_plans p ON p.job_id=r.plan_job_id
		JOIN jobs old ON old.id=p.job_id AND old.agent_id=? AND old.task_id=p.parent_task_id
		WHERE r.plan_job_id=? AND r.ordinal=? AND p.parent_task_id=? AND p.project_id=?
		AND r.status='blocked' AND r.reason=? AND r.child_task_id IS NULL AND r.artifact_attempted=0`,
		j.Agent, predecessor.plan, predecessor.ordinal, j.Task, j.Project, pendingTrackedProductReason).Scan(&sourceIndex, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", workItemPlanning("product independence predecessor is not the exact blocked same-parent row")
	}
	if err != nil {
		return "", err
	}
	old, err := decodePersistedProductPlanResult(payload)
	if err != nil || sourceIndex < 0 || sourceIndex >= len(old.Actions) {
		return "", workItemPlanning("original product scope cannot be verified")
	}
	next := action
	next.IndependentProductReportID, next.PlanPredecessor = "", ""
	before, err := planActionFingerprint(old.Actions[sourceIndex])
	if err != nil {
		return "", err
	}
	after, err := planActionFingerprint(next)
	if err != nil {
		return "", err
	}
	if before != after {
		return "", workItemPlanning("product independence requires the unchanged prior work item")
	}
	return report, nil
}

// Assignment-plan indexes exclude the product question, which is handled
// before saving its companion work items. Stored results retain that action.
func decodePersistedProductPlanResult(payload []byte) (runtimeapi.Result, error) {
	result, err := decodePersistedResult(payload)
	if err != nil {
		return result, err
	}
	index := slices.IndexFunc(result.Actions, func(a runtimeapi.Action) bool {
		return a.Type == runtimeapi.ProductQuestionAction
	})
	if index >= 0 {
		result.Actions = slices.Delete(result.Actions, index, index+1)
	}
	return result, nil
}

// Only expose an exact, small same-parent proposal when one question is still
// the tracked issue blocker. The PO decides whether the two scopes are independent.
func offerProductIndependence(tx *sql.Tx, req runtimeapi.Request, view *runtimeapi.ReplanPlanRow, plan string, ordinal int, action runtimeapi.Action, issue trackedIssueRole) error {
	if !runtimeapi.ProductQuestionAllowed(req) || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 || action.ReuseWorkspaceJob != "" {
		return nil
	}
	type question struct{ report, text string }
	questions, err := querySlice(tx, `SELECT q.report_id,m.text FROM po_product_questions q
		JOIN messages m ON m.id=q.po_message_id AND m.sender=? AND m.role='po' AND m.task_id=q.parent_id AND m.project_id=?
		JOIN accepted_task_reports a ON a.message_id=q.report_id
		JOIN project_tracked_issue_work w ON w.child_task_id=a.task_id AND w.project_id=m.project_id
		JOIN po_assignment_plans p ON p.job_id=? AND p.parent_task_id=q.parent_id
		JOIN po_assignment_plan_rows r ON r.plan_job_id=p.job_id AND r.ordinal=? AND r.reason=?
		WHERE q.parent_id=? AND q.assessment_id IS NULL AND w.source=? AND w.issue_id=? AND w.work_role<>?
		LIMIT 2`, func(rows *sql.Rows) (question, error) {
		var q question
		err := rows.Scan(&q.report, &q.text)
		return q, err
	}, req.AgentID, req.ProjectID, plan, ordinal, pendingTrackedProductReason, req.TaskID, issue.source, issue.issue, issue.role)
	if err != nil || len(questions) != 1 {
		return err
	}
	payload, err := json.Marshal(action)
	if err != nil {
		return err
	}
	if len(payload)+len(questions[0].text) > 8192 {
		return nil
	}
	view.ProductIndependenceReport = questions[0].report
	view.ProductIndependenceQuestion = questions[0].text
	view.ProductIndependenceAction = string(payload)
	return nil
}
