package runtimeapi

import "reflect"

func ValidIsolatedIntakeResult(req Request, result Result) bool {
	if !req.IsolatedOperatorIntake || !req.IsolatedDirectAssignment || req.Role != "po" || req.Kind != "assignment" ||
		len(result.Text) > 4096 || len(result.Attachments) != 0 || len(result.Actions) > 1 {
		return false
	}
	if len(result.Actions) == 0 {
		return true
	}
	a := result.Actions[0]
	if a.Recipient == "" || len(a.DependsOn) != 0 ||
		(len(req.LocalCandidateReportIDs) == 0 && len(a.ReferenceIDs) != 0) ||
		(len(req.LocalCandidateReportIDs) != 0 && (len(a.ReferenceIDs) == 0 || len(a.ReferenceIDs) > 32)) {
		return false
	}
	return reflect.DeepEqual(a, Action{Type: "queue_work_item", Project: req.ProjectID, Recipient: a.Recipient, DependsOn: a.DependsOn, ReferenceIDs: a.ReferenceIDs})
}
