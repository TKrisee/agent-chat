package runtimeapi

import (
	"reflect"
	"slices"
	"strings"
)

// ValidBacklogPreparationOnlyResult checks the shape of an isolated
// preparation pass. The service still rechecks the grant and live scope.
func ValidBacklogPreparationOnlyResult(req Request, result Result) bool {
	p := req.BacklogPlan
	if p == nil || !p.PreparationOnly || req.Role != "po" || req.Kind != BacklogPlanKind ||
		req.ProjectID == "" || len(result.Attachments) != 0 || len(result.Actions) > len(p.Issues) {
		return false
	}
	if len(result.Actions) == 0 {
		return strings.TrimSpace(result.Text) != ""
	}
	seen := make(map[string]bool, len(result.Actions))
	for _, action := range result.Actions {
		if action.Type != BacklogPlanPreparationAction || action.Project != req.ProjectID || action.BacklogDisposition != "ready" ||
			action.Recipient == "" || strings.TrimSpace(action.Title) == "" || len(action.Title) > 250 ||
			strings.TrimSpace(action.Body) == "" || len(action.Body) > 64*1024 || len(action.DependsOn) != 0 ||
			seen[action.BacklogIssueID] {
			return false
		}
		if !validBacklogReferenceSelection(p.References, action.ReferenceIDs) {
			return false
		}
		action.DependsOn = nil
		action.ReferenceIDs = nil
		if !reflect.DeepEqual(action, Action{
			Type: action.Type, Project: action.Project, Title: action.Title, Body: action.Body, Recipient: action.Recipient,
			BacklogIssueID: action.BacklogIssueID, BacklogIssueRevision: action.BacklogIssueRevision, BacklogDisposition: action.BacklogDisposition,
		}) {
			return false
		}
		if !slices.ContainsFunc(p.Issues, func(issue BacklogIssue) bool {
			return issue.ID == action.BacklogIssueID && issue.Revision == action.BacklogIssueRevision &&
				issue.StateType != "completed" && issue.StateType != "canceled"
		}) || !slices.ContainsFunc(p.Workers, func(worker BacklogWorker) bool { return worker.ID == action.Recipient }) {
			return false
		}
		seen[action.BacklogIssueID] = true
	}
	return true
}

func validBacklogReferenceSelection(offered []BacklogReference, selected []string) bool {
	if len(selected) > MaxBacklogReferences {
		return false
	}
	seen := make(map[string]bool, len(selected))
	for _, id := range selected {
		if id == "" || seen[id] || !slices.ContainsFunc(offered, func(ref BacklogReference) bool { return ref.ID == id }) {
			return false
		}
		seen[id] = true
	}
	return true
}
