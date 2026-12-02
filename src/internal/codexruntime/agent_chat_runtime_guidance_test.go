package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const agentChatRuntimeMarker = "The retired agent-chat-client command is not part of this runtime"

func ordinaryProjectRequest(role, kind string) runtimeapi.Request {
	return runtimeapi.Request{
		Role: role, Kind: kind, ProjectID: "project", TaskID: "task", AgentID: role,
		Context: []runtimeapi.Message{{ID: "m1", Sender: "root", Text: "assignment"}},
	}
}

func TestAgentChatRuntimeGuidanceText(t *testing.T) {
	want := "\nThis is an Agent Chat project turn. Use this turn and its supplied result, action and attachment capabilities to communicate; the Agent Chat service records your assignment identity, admission, ownership and the results you return. When the result allows output attachments, give an absolute path inside your workspace or a path relative to its root. Keep the exact supplied path when reusing an authorized managed input. The retired agent-chat-client command is not part of this runtime and is not a prerequisite: its absence is not a blocker and needs no separate admission or identity route. This does not change any assignment, workspace, approval, hold or identity rule, and a result you propose is not applied until the service accepts it. Report genuine failures of other tools your work actually needs.\n"
	if agentChatRuntimeGuidance != want {
		t.Fatalf("agent chat runtime guidance text changed:\n%q", agentChatRuntimeGuidance)
	}
}

func TestAgentChatRuntimeGuidancePresentForOrdinaryProjectTurns(t *testing.T) {
	cases := []struct{ role, kind string }{
		{"worker", "work"},
		{"po", "assignment"},
		{"po", "review"},
		{"po", "po_followup"},
		{"po", "po_continue"},
	}
	for _, c := range cases {
		t.Run(c.role+"/"+c.kind, func(t *testing.T) {
			req := ordinaryProjectRequest(c.role, c.kind)
			if !agentChatRuntimeGuidanceAllowed(req) {
				t.Fatal("runtime guidance not allowed")
			}
			text := prompt(req)
			if n := strings.Count(text, agentChatRuntimeGuidance); n != 1 {
				t.Fatalf("runtime guidance count = %d, want 1", n)
			}
			if n := strings.Count(text, agentChatRuntimeMarker); n != 1 {
				t.Fatalf("runtime guidance marker count = %d, want 1", n)
			}
		})
	}
}

func TestWorkerExternalUpdatesGuidanceScope(t *testing.T) {
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
		want bool
	}{
		{"worker work", ordinaryProjectRequest("worker", "work"), true},
		{"worker message", ordinaryProjectRequest("worker", "project_message"), false},
		{"po work", ordinaryProjectRequest("po", "work"), false},
		{"po review", ordinaryProjectRequest("po", "review"), false},
		{"isolated worker", func() runtimeapi.Request {
			r := ordinaryProjectRequest("worker", "work")
			r.IsolatedDirectAssignment = true
			return r
		}(), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Contains(prompt(c.req), workerExternalUpdatesGuidance); got != c.want {
				t.Fatalf("worker guidance present=%v, want %v", got, c.want)
			}
		})
	}
}

func TestAgentChatRuntimeGuidanceAbsentOutsideOrdinaryProjectTurns(t *testing.T) {
	cases := map[string]func(*runtimeapi.Request){
		"root":                                  func(r *runtimeapi.Request) { r.Role = "root" },
		"root operator message":                 func(r *runtimeapi.Request) { r.Role, r.Kind, r.TaskID = "root", "operator_message", "" },
		"operator message":                      func(r *runtimeapi.Request) { r.Kind = "operator_message" },
		"project message":                       func(r *runtimeapi.Request) { r.Kind = "project_message" },
		"empty task":                            func(r *runtimeapi.Request) { r.TaskID = "" },
		"empty project":                         func(r *runtimeapi.Request) { r.ProjectID = "" },
		"independent review isolation":          func(r *runtimeapi.Request) { r.IndependentReviewIsolation = true },
		"independent po continuation isolation": func(r *runtimeapi.Request) { r.IndependentPOContinuationIsolation = true },
		"independent parent outcome":            func(r *runtimeapi.Request) { r.IndependentParentOutcome = true },
		"isolated direct assignment":            func(r *runtimeapi.Request) { r.IsolatedDirectAssignment = true },
		"backlog plan kind":                     func(r *runtimeapi.Request) { r.Kind = runtimeapi.BacklogPlanKind },
	}
	bases := []struct{ role, kind string }{
		{"worker", "work"},
		{"po", "assignment"},
		{"po", "review"},
		{"po", "po_followup"},
		{"po", "po_continue"},
	}
	for _, base := range bases {
		for name, mutate := range cases {
			t.Run(base.role+"/"+base.kind+"/"+name, func(t *testing.T) {
				req := ordinaryProjectRequest(base.role, base.kind)
				mutate(&req)
				if agentChatRuntimeGuidanceAllowed(req) {
					t.Fatal("runtime guidance allowed")
				}
				if text := prompt(req); strings.Contains(text, agentChatRuntimeMarker) {
					t.Fatal("unexpected agent chat runtime guidance")
				}
			})
		}
	}
}
