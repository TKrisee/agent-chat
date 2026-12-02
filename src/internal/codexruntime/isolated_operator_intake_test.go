package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestIsolatedOperatorIntakeNativeWorkerSelection(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Kind, req.Role, req.ProjectID, req.TaskID = "assignment", "po", "fixture", "task"
	req.IsolatedDirectAssignment, req.IsolatedOperatorIntake = true, true
	req.Context = []runtimeapi.Message{
		{ID: "operator", Sender: "operator", Role: "operator", Text: "Current instruction"},
		{ID: "brief", Sender: "service", Role: "system", Text: "Immutable scoped brief"},
		{ID: "denial", Sender: "operator", Role: "operator", Text: "Separate denial"},
		{ID: "worker", Sender: "service", Role: "system", Text: "Registered Worker"},
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 1 and .properties.actions.items.properties.type.enum == ["queue_work_item"] and .properties.actions.items.properties.title.enum == [""] and .properties.attachments.maxItems == 0`)
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	raw := `{"text":"","actions":[{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
	t.Setenv("FAKE_RESULT", raw)
	got, err := r.Execute(context.Background(), req)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Recipient != "worker" {
		t.Fatalf("selection: %+v %v", got, err)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{"--ignore-user-config", "read-only", "shell_tool", "web_search", "multi_agent_v2"} {
		if !strings.Contains(string(args), x) {
			t.Fatalf("missing isolation flag %q", x)
		}
	}
	if strings.Contains(string(args), "--enable\nmulti_agent_v2") {
		t.Fatal("native subagent delegation was re-enabled")
	}
	if _, err = readRaw(t, req, strings.Replace(raw, `"body":""`, `"body":"Altered scope"`, 1)); err == nil {
		t.Fatal("worker selection broadened work")
	}
}
