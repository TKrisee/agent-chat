package runtimeapi

// PODecisionTurn identifies the ordinary task turns supported by a typed PO decision.
func PODecisionTurn(kind string) bool {
	switch kind {
	case "assignment", "po_followup", "po_continue", "approval_approved", "approval_denied":
		return true
	}
	return false
}

func (r Request) PODecisionActionAllowed(a string) bool {
	if !r.PODecisionAssignment || r.Kind == "approval_denied" {
		return false
	}
	switch a {
	case "report", "report_progress", "hold_task":
		return true
	case "request_approval":
		return r.Kind != "approval_approved"
	}
	return false
}
