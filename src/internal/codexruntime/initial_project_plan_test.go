package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitialProjectPlanNativeContract(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task"}
	old := fingerprint(req)
	oldSchema := newJobSchema(req)
	req.InitialProjectPlan = true
	if fingerprint(req) == old || !strings.Contains(prompt(req), "plan_key") {
		t.Fatal("missing capability binding or guidance")
	}
	schema := newJobSchema(req)
	cmd := exec.Command("jq", "-e", `.properties.actions.items | (.required | index("plan_key") != null) and (.properties | has("external_issue_id") and has("plan_blocked_reason"))`)
	cmd.Stdin = strings.NewReader(schema)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, out)
	}
	if strings.Contains(oldSchema, "plan_key") {
		t.Fatal("legacy schema changed")
	}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	raw := `{"text":"","actions":[{"type":"queue_work_item","project":"project","title":"Work","body":"Brief","recipient":"worker","external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"art","plan_key":"one","plan_blocked_reason":"waiting"}],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := r.readResult(context.Background(), dir, req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].PlanKey != "one" || result.Actions[0].ExternalIssueRole != "art" {
		t.Fatalf("plan lost: %+v %v", result, err)
	}
	req.InitialProjectPlan = false
	if _, err = r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("legacy request accepted plan fields")
	}
	req.InitialProjectPlan = true
	req.FastHandoff = true
	if initialProjectPlanAllowed(req) {
		t.Fatal("fast mode widened")
	}
}

func TestArtifactRecoveryActionRequiresCapability(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task", InitialProjectPlan: true, ArtifactRecovery: true}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	raw := `{"text":"","actions":[{"type":"request_artifact","project":"project","title":"Missing review file","body":"Please provide the evidence.","recipient":"","reply_to":"source","plan_key":"item"}],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := r.readResult(context.Background(), dir, req)
	if err != nil || len(out.Actions) != 1 || out.Actions[0].ReplyTo != "source" || out.Actions[0].Title != "Missing review file" {
		t.Fatalf("request: %+v %v", out, err)
	}
	for _, tc := range []struct {
		name, output, reason string
	}{
		{"oversized title", strings.Replace(raw, "Missing review file", strings.Repeat("x", 251), 1), "invalid_result_shape"},
		{"redirected recipient", strings.Replace(raw, `"recipient":""`, `"recipient":"another-agent"`, 1), "role_action_not_allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(tc.output), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.readResult(context.Background(), dir, req); validationCode(err) != tc.reason {
				t.Fatalf("got %v, want %s", err, tc.reason)
			}
		})
	}
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	req.ArtifactRecovery = false
	if _, err = r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("request without capability accepted")
	}
}

func TestCleanWorkspaceCapabilityAndMutualExclusion(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task", CleanWorkspaceSelection: true}
	c := exec.Command("jq", "-e", `.properties.actions.items | (.required | index("clean_workspace") != null) and (.properties.clean_workspace.type == "boolean")`)
	c.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, out)
	}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		reuse   string
		allowed bool
	}{{"", true}, {"existing", false}} {
		raw := `{"text":"","actions":[{"type":"queue_work_item","project":"project","title":"Work","body":"Brief","recipient":"worker","clean_workspace":true,"reuse_workspace_job":"` + tc.reuse + `"}],"attachments":[]}`
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := r.readResult(context.Background(), dir, req)
		if (err == nil) != tc.allowed || tc.allowed && !out.Actions[0].CleanWorkspace {
			t.Fatalf("reuse %q: %+v %v", tc.reuse, out, err)
		}
	}
	req.CleanWorkspaceSelection = false
	if _, err := r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("legacy request accepted capability field")
	}
}
