package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func planningRequest(kind string) runtimeapi.Request {
	return runtimeapi.Request{ID: "id", Role: "po", Kind: kind, AgentID: "po", ProjectID: "project", TaskID: "task", InitialProjectPlan: true, ReferenceSelection: true,
		Context: []runtimeapi.Message{{ID: "m1", Sender: "root", Text: "assignment"}}}
}

func TestPOPlanningGuidanceScope(t *testing.T) {
	delta := planningRequest("po_followup")
	delta.DeltaPlanning = true
	parent := planningRequest("po_followup")
	parent.ParentPlanning = true
	isolated := planningRequest("assignment")
	isolated.IsolatedDirectAssignment = true
	independent := planningRequest("po_followup")
	independent.IndependentParentOutcome = true
	reportOnly := planningRequest("po_followup")
	reportOnly.ReportOnly = true
	noPlan := planningRequest("assignment")
	noPlan.InitialProjectPlan = false
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
		want int
	}{
		{"initial assignment", planningRequest("assignment"), 1},
		{"continue", planningRequest("po_continue"), 1},
		{"followup", planningRequest("po_followup"), 1},
		{"delta planning", delta, 1},
		{"parent planning", parent, 1},
		{"isolated direct assignment", isolated, 0},
		{"independent parent outcome", independent, 0},
		{"report only", reportOnly, 0},
		{"no plan offered", noPlan, 0},
		{"po review", ordinaryProjectRequest("po", "review"), 0},
		{"worker work", ordinaryProjectRequest("worker", "work"), 0},
		{"po group message", ordinaryProjectRequest("po", "project_message"), 0},
		{"root operator message", rootRequest("operator_message", false), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Count(prompt(c.req), poPlanningGuidance); got != c.want {
				t.Fatalf("planning guidance count = %d, want %d", got, c.want)
			}
		})
	}
}

func TestPOPlanningGuidanceContent(t *testing.T) {
	for _, want := range []string{
		"Plan deliverables first", "each appointed worker", "do not substitute audits",
		"each worker's managed workspace", "only when the app offers it",
		"The owners are the appointed workers, you, Root and the operator", "Do not invent owners, services or infrastructure",
		"only when the assignment or authorized records name it", "route that need through Root",
		"investigate and recover within its own lane first",
		"Block only the item", "do not chain unrelated items",
		"art, concept and release approvals", "rights and provenance", "authorized records or applicable safeguards", "uncertain effects",
		"plan_blocked_reason", "Progress notes and blocked reasons do not deliver an approval request",
		"one standalone request_approval for an independently answerable choice", "exact question, available options, and which work it would unblock",
		"Continue unaffected work", "authority only for the work it expressly covers",
	} {
		if !strings.Contains(poPlanningGuidance, want) {
			t.Fatalf("planning guidance lacks %q", want)
		}
	}
	// Shipped guidance stays project-neutral.
	lower := strings.ToLower(poPlanningGuidance)
	for _, specific := range []string{"unity", "blender", "steam", "desktop", "archive", "linear", "map", "model"} {
		if strings.Contains(lower, specific) {
			t.Fatalf("planning guidance names project-specific tooling %q", specific)
		}
	}
}
