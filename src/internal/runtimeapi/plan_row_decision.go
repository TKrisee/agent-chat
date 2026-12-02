package runtimeapi

import (
	"reflect"
	"strings"
)

const PlanRowDecisionKind = "po_plan_row_decision"

func ValidPlanRowDecisionResult(req Request, result Result) bool {
	if req.Kind == PlanRowAnswerKind {
		if req.Role != "po" || len(result.Attachments) != 0 || len(result.Text) > 4096 || len(result.Actions) > 1 {
			return false
		}
		return len(result.Actions) == 0 || req.PlanRowAnswerAuthorized && reflect.DeepEqual(result.Actions[0],
			Action{Type: "queue_work_item", Project: req.ProjectID, DependsOn: result.Actions[0].DependsOn, ReferenceIDs: result.Actions[0].ReferenceIDs}) &&
			len(result.Actions[0].DependsOn) == 0 && len(result.Actions[0].ReferenceIDs) == 0
	}
	if req.Kind != PlanRowDecisionKind || req.Role != "po" || strings.TrimSpace(result.Text) != "" ||
		len(result.Attachments) != 0 || len(result.Actions) > 1 {
		return false
	}
	if len(result.Actions) == 0 {
		return true
	}
	action := result.Actions[0]
	if action.Type != "request_approval" || action.Project != req.ProjectID || strings.TrimSpace(action.Title) == "" ||
		len(action.Title) > 250 || strings.TrimSpace(action.Body) == "" || len(action.Body) > 4096 ||
		(action.Recipient != "" && action.Recipient != "operator") || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 {
		return false
	}
	return reflect.DeepEqual(action, Action{Type: action.Type, Project: action.Project, Title: action.Title, Body: action.Body, Recipient: action.Recipient,
		DependsOn: action.DependsOn, ReferenceIDs: action.ReferenceIDs})
}

const PlanRowAnswerKind = "po_plan_row_answer"
const PlanDecisionAction = "request_plan_decision"

func IsPlanRowDecisionJob(kind string) bool {
	return kind == PlanRowDecisionKind || kind == PlanRowAnswerKind
}

func ValidPlanDecisionAction(project string, a Action) bool {
	if a.Type != PlanDecisionAction || a.PlanKey == "" || len(a.ReferenceIDs) > 16 || (a.PlanDecisionEvidence != "" && a.PlanDecisionEvidence != "visual") {
		return false
	}
	a.Type, a.PlanKey, a.ReferenceIDs, a.PlanDecisionEvidence = "request_approval", "", nil, ""
	req := Request{Kind: PlanRowDecisionKind, Role: "po", ProjectID: project}
	return ValidPlanRowDecisionResult(req, Result{Actions: []Action{a}})
}
