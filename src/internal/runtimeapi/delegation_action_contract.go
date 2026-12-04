package runtimeapi

// DelegationActionContract adds action-specific guidance and bindings to
// mixed turns without changing the fields or permissions of sibling actions.
type DelegationActionContract struct {
	action      string
	project     string
	fields      []actionField
	description string
}

func MixedDelegationActionContract(req Request) (DelegationActionContract, bool) {
	switch {
	case req.Role == "root" && req.AgentID == "root" && req.Kind == "operator_message" &&
		req.TaskID == "" && req.RootFileHandoffProject == "" && !req.LocalCandidateIntake:
		return DelegationActionContract{action: "delegate", description: "For delegate, select the exact existing project ID, give the task a title and brief, and leave recipient empty. Agent Chat routes it to the current appointed project owner."}, true
	case req.Role == "po" && req.ProjectID != "" && req.TaskID != "" &&
		(req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup" || req.Kind == "review") &&
		!req.IsolatedDirectAssignment && !req.IsolatedOperatorIntake && !req.IndependentPOContinuationIsolation &&
		!req.IndependentParentOutcome && !req.IndependentReviewIsolation && !req.FastHandoff && !req.ReportOnly &&
		!req.PlanRetirementOnly && !req.ChildReceiptOnly && !req.ChildHoldReview && !req.ParentHoldProgressReview &&
		!req.BlockedParentReceiptReview && !req.PODecisionAssignment && len(req.ReviewBatch) == 0:
		contract := DelegationActionContract{action: "queue_work_item", project: req.ProjectID,
			description: "For queue_work_item, leave project empty to use the current project. Supply a title, an actionable body, and the exact ID or name of a same-project worker. Select an eligible worker from the available context or one created in this response before the assignment."}
		if req.ReferenceSelection && req.ActionOffersPinned {
			refs := offerIDs(req.ActionReferenceIDs)
			description, limit := "Choose exact attachment IDs from the app-pinned offer, or leave the list empty.", 32
			if len(refs) == 0 {
				description, limit = "No attachments are offered for this action. Leave reference_ids empty.", 0
			}
			contract.fields = append(contract.fields, actionIDsField("reference_ids", description, refs, 0, limit,
				func(a Action) []string { return a.ReferenceIDs }, func(a *Action, refs []string) { a.ReferenceIDs = refs }))
		}
		return contract, true
	default:
		return DelegationActionContract{}, false
	}
}

func (c DelegationActionContract) Action() string { return c.action }

func (c DelegationActionContract) Guidance() string {
	guidance := c.description
	for _, field := range c.fields {
		guidance += " " + field.description
	}
	return guidance
}

func (c DelegationActionContract) Normalize(action Action) (Action, bool) {
	if action.Type != c.action {
		return action, true
	}
	if c.project != "" {
		if action.Project != "" && action.Project != c.project {
			return Action{}, false
		}
		action.Project = c.project
	}
	for _, field := range c.fields {
		if !field.copy(&action, action) {
			return Action{}, false
		}
	}
	return action, true
}
