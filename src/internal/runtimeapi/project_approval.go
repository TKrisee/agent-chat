package runtimeapi

import "reflect"

// The ordinary action's depends_on list identifies affected existing child
// tasks when used on a standalone PO request_approval.
func ScopedProjectDecisionAllowed(r Request) bool {
	return r.Role == "po" && r.ProjectID != "" && r.TaskID != "" && r.InitialProjectPlan &&
		(r.Kind == "assignment" || r.Kind == "po_continue" || r.Kind == "po_followup" && r.ParentPlanning) &&
		!r.IsolatedDirectAssignment && !r.IsolatedOperatorIntake && !r.IndependentParentOutcome &&
		!r.IndependentReviewIsolation && !r.IndependentPOContinuationIsolation && !r.ReportOnly &&
		!r.ChildReceiptOnly && !r.ChildHoldReview && !r.ParentHoldProgressReview && !r.PlanRetirementOnly &&
		!r.CorrectionPreapplyReport && !r.FastHandoff && !r.POIntake && len(r.ReviewBatch) == 0
}

const ProjectApprovalAssessmentAction = "assess_project_approval"

func ProjectApprovalAssessmentAllowed(r Request) bool {
	return r.Role == "po" && r.Kind == "approval_approved" && r.ProjectID != "" && r.TaskID != "" && r.ProjectApprovalAnswer
}

func ProjectApprovalAssessmentShape(a Action) bool {
	if a.Type != ProjectApprovalAssessmentAction || a.Project == "" || a.Task == "" ||
		(a.Body != "retain_original" && a.Body != "revise_within_grant" && a.Body != "needs_revision") {
		return false
	}
	a.Type, a.Project, a.Task, a.Body = "", "", "", ""
	if len(a.DependsOn) == 0 {
		a.DependsOn = nil
	}
	if len(a.ReferenceIDs) == 0 {
		a.ReferenceIDs = nil
	}
	return reflect.DeepEqual(a, Action{})
}
