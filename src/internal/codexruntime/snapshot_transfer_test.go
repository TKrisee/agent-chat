package codexruntime

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotTransferNativeActionContract(t *testing.T) {
	const action = `{"text":"","actions":[{"type":"transfer_snapshot_work","project":"alpha","title":"","task":"child","recipient":"eligible-worker","body":""}],"attachments":[]}`
	for _, tc := range []struct {
		name, kind, value string
		offer, accepted   bool
	}{
		{"ordinary follow-up", "po_followup", action, true, true},
		{"initial assignment", "assignment", action, false, false},
		{"rewritten brief", "po_followup", strings.Replace(action, `"body":""`, `"body":"Changed."`, 1), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", tc.kind, "alpha", "parent"
			check := `any(.properties.actions.items.properties.type.enum[]; . == "transfer_snapshot_work")`
			if !tc.offer {
				check += " | not"
			}
			jq := exec.Command("jq", "-e", check)
			jq.Stdin = strings.NewReader(newJobSchema(req))
			if err := jq.Run(); err != nil {
				t.Fatalf("scope of native schema: %v", err)
			}
			t.Setenv("FAKE_RESULT", tc.value)
			result, err := r.Execute(context.Background(), req)
			if !tc.accepted {
				if err == nil {
					t.Fatal("native decoder accepted out-of-scope transfer")
				}
				return
			}
			if err != nil || len(result.Actions) != 1 || result.Actions[0].Type != runtimeapi.TransferSnapshotWorkAction || result.Actions[0].Task != "child" || result.Actions[0].Recipient != "eligible-worker" {
				t.Fatalf("native transfer decode: %+v %v", result.Actions, err)
			}
		})
	}
}
