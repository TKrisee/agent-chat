package runtimeapi

import "reflect"

const LocalCandidateRowLimit = 12

func ValidIsolatedIntakeResult(req Request, result Result) bool {
	if !req.IsolatedOperatorIntake || !req.IsolatedDirectAssignment || req.Role != "po" || req.Kind != "assignment" ||
		len(result.Text) > 4096 || len(result.Attachments) != 0 || len(result.Actions) > max(1, len(req.LocalCandidateIssueKeys)) {
		return false
	}
	for _, a := range result.Actions {
		batch := len(req.LocalCandidateIssueKeys) != 0
		if a.Recipient == "" || (batch && a.PlanKey == "") || (!batch && (a.PlanKey != "" || len(a.DependsOn) != 0)) || len(a.DependsOn) > LocalCandidateRowLimit ||
			(len(req.LocalCandidateReportIDs) == 0 && len(a.ReferenceIDs) != 0) ||
			(len(req.LocalCandidateReportIDs) != 0 && ((!batch && len(a.ReferenceIDs) == 0) || len(a.ReferenceIDs) > 32)) {
			return false
		}
		if !reflect.DeepEqual(a, Action{Type: "queue_work_item", Project: req.ProjectID, Recipient: a.Recipient, PlanKey: a.PlanKey, DependsOn: a.DependsOn, ReferenceIDs: a.ReferenceIDs}) {
			return false
		}
	}
	return true
}
