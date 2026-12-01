package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"strings"
	"testing"
)

func TestDeltaPlanningPromptAndLegacyIdentity(t *testing.T) {
	req := runtimeapi.Request{ID: "id", Role: "po", Kind: "po_followup", ProjectID: "project", TaskID: "task", InitialProjectPlan: true}
	old := fingerprint(req)
	if !strings.Contains(prompt(req), "Prepare the complete independently runnable plan") {
		t.Fatal("legacy prompt changed")
	}
	req.DeltaPlanning = true
	req.CurrentPlanRows = []runtimeapi.CurrentPlanRow{{Key: "blocked", Status: "blocked"}}
	req.CurrentPlanTruncated = true
	p := prompt(req)
	if strings.Contains(p, "Prepare the complete independently runnable plan") || strings.Contains(p, "Plan the whole authorized scope") || !strings.Contains(p, "only genuinely new") || !strings.Contains(p, "absence from this list does not mean work is new") || !strings.Contains(p, `current_row key="blocked"`) {
		t.Fatalf("bad delta prompt: %s", p)
	}
	for _, field := range []string{"external_issue_source", "external_issue_id", "external_issue_role", "unique plan_key", "plan_blocked_reason"} {
		if !strings.Contains(p, field) {
			t.Fatalf("delta prompt missing %s", field)
		}
	}
	if fingerprint(req) == old {
		t.Fatal("delta absent from fingerprint")
	}
	req.DeltaPlanning = false
	req.CurrentPlanRows = nil
	req.CurrentPlanTruncated = false
	if fingerprint(req) != old {
		t.Fatal("zero-value delta changed legacy identity")
	}
	req.Kind = "assignment"
	if !strings.Contains(prompt(req), "Prepare the complete independently runnable plan") {
		t.Fatal("initial coverage changed")
	}
}
