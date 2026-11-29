package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPONativeSubagentPromptGuidance(t *testing.T) {
	for _, kind := range []string{"scope_review", "assignment", "po_continue", "po_followup", "review"} {
		t.Run(kind, func(t *testing.T) {
			guide := prompt(runtimeapi.Request{Role: "po", Kind: kind})
			for _, want := range []string{
				"When native subagents are available",
				"substantial independent review or verification",
				"bounded read-only checks that can run in parallel",
				"exact authorized inputs",
				"Keep a small routine review direct",
				"Native subagents return evidence only",
				"Read their completed findings",
				"The PO owns the decision",
				"persistent Agent Chat workers",
			} {
				if !strings.Contains(guide, want) {
					t.Errorf("missing native subagent guidance %q", want)
				}
			}
		})
	}
	for _, req := range []runtimeapi.Request{
		{Role: "po", Kind: "operator_message"},
		{Role: "po", Kind: "po_hold_investigation"},
		{Role: "worker", Kind: "work"},
		{Role: "root", Kind: "scope_decision"},
	} {
		t.Run(req.Role+"/"+req.Kind, func(t *testing.T) {
			if strings.Contains(prompt(req), "Native subagents return evidence only") {
				t.Error("native subagent guidance appeared outside an eligible PO turn")
			}
		})
	}
}
