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
		{"provider-populated flat fields", "po_followup", strings.Replace(action, `"title":"","task":"child","recipient":"eligible-worker","body":""`, `"task":"child","recipient":"eligible-worker","title":"Copied title","body":"Copied brief","reply_to":"copied-message","depends_on":[],"reuse_workspace_job":"","model":"","category":"implementation","model_reason":"Copied rationale","provider":"","effort":"high"`, 1), true, true},
		{"foreign project", "po_followup", strings.Replace(action, `"project":"alpha"`, `"project":"foreign"`, 1), true, false},
		{"malformed reply field", "po_followup", strings.Replace(action, `"body":""`, `"body":"","reply_to":42`, 1), true, false},
		{"replacement dependencies", "po_followup", strings.Replace(action, `"body":""`, `"body":"","depends_on":["different-child"]`, 1), true, false},
		{"workspace substitution", "po_followup", strings.Replace(action, `"body":""`, `"body":"","reuse_workspace_job":"foreign-job"`, 1), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", tc.kind, "alpha", "parent"
			req.ModelSelection = true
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
			if err != nil || len(result.Actions) != 1 || !runtimeapi.SnapshotTransferActionShape(result.Actions[0]) || result.Actions[0].Project != "alpha" || result.Actions[0].Task != "child" || result.Actions[0].Recipient != "eligible-worker" {
				t.Fatalf("native transfer decode: %+v %v", result.Actions, err)
			}
		})
	}
}
