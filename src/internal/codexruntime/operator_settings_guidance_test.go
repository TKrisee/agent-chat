package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func rootRequest(kind string, localSupervisor bool) runtimeapi.Request {
	return runtimeapi.Request{Role: "root", Kind: kind, AgentID: "root", ProjectID: "project", TaskID: "task", LocalHoldSupervisor: localSupervisor,
		Context: []runtimeapi.Message{{ID: "m1", Sender: "operator", Text: "request"}}}
}

// Order: facts, worker, PO, Root operator_message, Root-owned hold.
var settingsGuidance = []string{settingsFactsGuidance, workerSettingsGuidance, poSettingsGuidance, rootOperatorSettingsGuidance, rootHoldSettingsGuidance}

func TestOperatorSettingsGuidanceScope(t *testing.T) {
	po, worker, none := []int{1, 0, 1, 0, 0}, []int{1, 1, 0, 0, 0}, []int{0, 0, 0, 0, 0}
	isolated := ordinaryProjectRequest("po", "assignment")
	isolated.IsolatedDirectAssignment = true
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
		want []int
	}{
		{"po assignment", ordinaryProjectRequest("po", "assignment"), po},
		{"po review", ordinaryProjectRequest("po", "review"), po},
		{"po followup", ordinaryProjectRequest("po", "po_followup"), po},
		{"po continue", ordinaryProjectRequest("po", "po_continue"), po},
		{"worker work", ordinaryProjectRequest("worker", "work"), worker},
		{"po operator message", ordinaryProjectRequest("po", "operator_message"), none},
		{"po group message", ordinaryProjectRequest("po", "project_message"), none},
		{"worker group message", ordinaryProjectRequest("worker", "project_message"), none},
		{"po isolated assignment", isolated, none},
		{"root operator message", rootRequest("operator_message", false), []int{0, 0, 0, 1, 0}},
		{"root owned hold", rootRequest("task_blocked", false), []int{0, 0, 0, 0, 1}},
		{"root local supervisor", rootRequest("task_blocked", true), none},
		{"root project report", rootRequest("project_report", false), none},
		{"root backlog", rootRequest("root_backlog", false), none},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prompt(c.req)
			got := make([]int, len(settingsGuidance))
			for i, g := range settingsGuidance {
				got[i] = strings.Count(text, g)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("settings guidance counts = %v, want %v", got, c.want)
				}
			}
		})
	}
}

func TestSettingsGuidanceKeepsActionsWithTheirRoles(t *testing.T) {
	// Workers only report to their PO; routing actions belong to the PO.
	for _, g := range []string{settingsFactsGuidance, workerSettingsGuidance} {
		for _, poOnly := range []string{"plan_blocked_reason", "recipient root", "hold_task", "request_approval", "resolve_hold"} {
			if strings.Contains(g, poOnly) {
				t.Fatalf("worker-visible settings guidance mentions %q", poOnly)
			}
		}
	}
	if !strings.Contains(workerSettingsGuidance, "receipt for your PO") || !strings.Contains(workerSettingsGuidance, "complete the unaffected work") {
		t.Fatal("worker settings guidance must route the requirement to the PO")
	}
	for _, want := range []string{"plan_blocked_reason", "recipient root", "progress or report", "continue independent items"} {
		if !strings.Contains(poSettingsGuidance, want) {
			t.Fatalf("PO settings guidance lacks %q", want)
		}
	}
	for _, g := range []string{poSettingsGuidance, rootOperatorSettingsGuidance, rootHoldSettingsGuidance} {
		for _, bad := range []string{"request a cross-project link", "agent-chat-client", "127.0.0.1", "/api/"} {
			if strings.Contains(strings.ToLower(g), bad) {
				t.Fatalf("settings guidance mentions %q", bad)
			}
		}
	}
}

func TestSettingsGuidanceDistinguishesIncidentalFromRequired(t *testing.T) {
	for _, want := range []string{"no canonical-source or related-project field", "Incidental optional configuration", "preserve explicitly required unavailable features as blockers"} {
		if !strings.Contains(settingsFactsGuidance, want) {
			t.Fatalf("settings facts lack %q", want)
		}
	}
	for _, want := range []string{"incidental setup step", "actually requires", "report the exact unsupported requirement to Root", "never silently drop a required deliverable"} {
		if !strings.Contains(poSettingsGuidance, want) {
			t.Fatalf("PO settings guidance lacks %q", want)
		}
	}
	for _, want := range []string{"out of executable PO briefs", "if it is incidental, say so once and leave it out", "actually requires it", "exact decision needed", "does not depend on it"} {
		if !strings.Contains(rootOperatorSettingsGuidance, want) {
			t.Fatalf("Root settings guidance lacks %q", want)
		}
	}
	for _, want := range []string{"confirm once it is applied", "treat approval only as that confirmation", "already within the authorized scope", "eligible for your resolution", "otherwise use one standalone request_approval with the exact decision"} {
		if !strings.Contains(rootHoldSettingsGuidance, want) {
			t.Fatalf("Root hold settings guidance lacks %q", want)
		}
	}
}
