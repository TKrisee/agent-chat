package codexruntime

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestForwardedWorkerQuestionNativeModes(t *testing.T) {
	for _, tc := range []struct {
		kind, role, action string
	}{
		{runtimeapi.RootWorkerQuestionKind, "root", runtimeapi.ForwardWorkerQuestionAction},
		{runtimeapi.POWorkerAnswerKind, "po", runtimeapi.RelayWorkerAnswerAction},
		{runtimeapi.WorkerQuestionAnswerKind, "worker", ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Kind, req.Role, req.TaskID = tc.kind, tc.role, ""
			req.ProjectID = "alpha"
			source := runtimeapi.Message{ID: "question", Sender: "worker", Role: "worker", Text: "Which layout?"}
			if tc.role == "root" {
				req.AgentID = "root"
				source.Sender, source.Role = "po", "po"
				req.Context = []runtimeapi.Message{source}
			} else {
				req.Context = []runtimeapi.Message{source, {ID: "answer", Sender: "operator", Role: "operator", Text: "Left."}}
			}
			expr := `.properties.actions.maxItems == 0`
			actions := "[]"
			if tc.action != "" {
				expr = fmt.Sprintf(`.properties.actions.items.properties.type.enum == [%q]`, tc.action)
				recipient := ""
				if tc.role == "po" {
					recipient = "worker"
				}
				actions = fmt.Sprintf(`[{"type":%q,"project":"alpha","title":"","body":"","recipient":%q,"reply_to":"question","depends_on":[]}]`, tc.action, recipient)
			}
			cmd := exec.Command("jq", "-e", expr)
			cmd.Stdin = strings.NewReader(newJobSchema(req))
			if err := cmd.Run(); err != nil {
				t.Fatalf("unscoped action schema: %v", err)
			}
			t.Setenv("FAKE_RESULT", fmt.Sprintf(`{"text":"done","actions":%s,"attachments":[]}`, actions))
			result, err := r.Execute(context.Background(), req)
			if err != nil || tc.action != "" && (len(result.Actions) != 1 || result.Actions[0].Type != tc.action) {
				t.Fatalf("question action did not decode: %+v %v", result, err)
			}
			if tc.role == "worker" && len(result.Actions) != 0 {
				t.Fatal("worker can do more than respond")
			}
		})
	}
}
