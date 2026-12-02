package runtimeapi

import "reflect"

const TransferSnapshotWorkAction = "transfer_snapshot_work"

func SnapshotTransferAllowed(req Request) bool {
	return req.Role == "po" && req.Kind == "po_followup" && req.ProjectID != "" && req.TaskID != "" &&
		!req.ReportOnly && !req.POIntake && !req.FastHandoff && !req.IsolatedOperatorIntake &&
		!req.IndependentParentOutcome && !req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation &&
		!req.IsolatedDirectAssignment && !req.PlanRetirementOnly && !req.CorrectionPreapplyReport &&
		!req.BlockedParentReceiptReview && !req.ChildReceiptOnly && !req.ChildHoldReview &&
		!req.ParentHoldProgressReview && len(req.ReviewBatch) == 0
}

func SnapshotTransferActionShape(action Action) bool {
	if action.Type != TransferSnapshotWorkAction || action.Project == "" || action.Task == "" || action.Recipient == "" ||
		len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 {
		return false
	}
	action.Type, action.Project, action.Task, action.Recipient = "", "", "", ""
	action.DependsOn, action.ReferenceIDs = nil, nil
	return reflect.DeepEqual(action, Action{})
}
