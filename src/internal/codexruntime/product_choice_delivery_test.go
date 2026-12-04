package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestNativeStructuredChoiceDeliveryGuidance(t *testing.T) {
	for _, kind := range []string{"operator_message", "po_followup", runtimeapi.RootWorkerQuestionKind, runtimeapi.RootProductChoiceAnswerKind} {
		t.Run(kind, func(t *testing.T) {
			r, req, d := setup(t)
			req.Role, req.AgentID, req.Kind, req.TaskID, req.Scratch = "root", "root", kind, "", ""
			cue := "Use single with both limits set to 1"
			filter := `.properties.actions.items.properties.type.enum | index("request_product_choice") != null`
			if kind == "po_followup" {
				req.Role, req.AgentID, req.TaskID = "po", "po", "task"
				req.ReferenceSelection, req.InitialProjectPlan, req.ParentPlanning = true, true, true
				cue = "Structured informational choices use product_choice"
				filter = `.properties.actions.items | any(.anyOf[]; (.required|index("product_choice")!=null) and (.properties.type.enum|index("request_product_question")!=null))`
			}
			if kind == runtimeapi.RootWorkerQuestionKind {
				req.Context = []runtimeapi.Message{{ID: "exact-question", Sender: "po", Role: "po", Text: "Which preview should we use?"}}
				cue = "Agent Chat displays the recorded option labels separately"
				req.Instructions = cue + ". Keep the question in body."
				filter = `.properties.actions.items.properties.type.enum == ["forward_worker_question"]`
			}
			if kind == runtimeapi.RootProductChoiceAnswerKind {
				req.Context = []runtimeapi.Message{
					{ID: "exact-card", Sender: "root", Role: "root", Text: "Which preview should we use?"},
					{ID: "exact-selection", Sender: "operator", Role: "operator", Text: "Side view (side)"},
				}
				cue = `quoted data: "Side view (side)"`
				filter = `.properties.actions.maxItems==0 and .properties.attachments.maxItems==0`
			}
			argsFile := filepath.Join(d, "args")
			t.Setenv("FAKE_ARGS", argsFile)
			t.Setenv("FAKE_RESULT", `{"text":"Informational fixture only.","actions":[],"attachments":[]}`)
			if _, err := r.Execute(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			input, err := os.ReadFile(filepath.Join(d, "input"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(input), cue) {
				t.Fatalf("native %s prompt missing %q", kind, cue)
			}
			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(args), "\n")
			for i, x := range lines {
				if x == "--output-schema" && i+1 < len(lines) {
					schema, err := os.ReadFile(lines[i+1])
					if err != nil {
						t.Fatal(err)
					}
					schemaCheck(t, string(schema), filter)
					return
				}
			}
			t.Fatal("native invocation did not receive a schema")
		})
	}
}
