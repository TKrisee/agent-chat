package codexruntime

import (
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func poNativeSubagentTurn(req runtimeapi.Request) bool {
	if req.Role != "po" || req.IndependentReviewIsolation || req.IndependentPOContinuationIsolation || req.IndependentParentOutcome || req.PlanRetirementOnly {
		return false
	}
	switch req.Kind {
	case "assignment", "po_continue", "po_followup", "review":
		return true
	default:
		return false
	}
}

func writePONativeSubagentGuidance(b *strings.Builder, req runtimeapi.Request) {
	if !poNativeSubagentTurn(req) {
		return
	}
	b.WriteString("\nWhen native subagents are available, split substantial independent review or verification into bounded read-only checks that can run in parallel. Give each helper one question, the exact authorized inputs it needs, and the evidence to return. Keep a small routine review direct.\n")
	b.WriteString("Native subagents return evidence only. They must stay within the assigned read scope and preserve privacy, stops, holds, and approvals. They do not change files, contact others, take decisions, or dispatch work. Read their completed findings, reconcile any disagreement against the receipts, and state what remains unverified before acting. The PO owns the decision and submits durable work for persistent Agent Chat workers through the normal task actions.\n")
}
