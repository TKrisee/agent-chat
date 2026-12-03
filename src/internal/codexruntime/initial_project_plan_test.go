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

// The strict schema requires every offered field on every row, so a native
// request_artifact can carry copies of its companion work row's fields. The
// decoder clears the fields the request never reads and keeps its identity,
// target and capability checks.
func TestArtifactRequestIgnoresUnusedWorkRowFields(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task", InitialProjectPlan: true, ArtifactRecovery: true, ModelSelection: true, ReferenceSelection: true, CleanWorkspaceSelection: true}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	const work = `{"type":"queue_work_item","project":"project","title":"Blocked item","body":"Brief","recipient":"worker","task":"","reply_to":"","depends_on":["prep"],"reuse_workspace_job":"job-1","reference_ids":[],"model":"","category":"implementation","model_reason":"Needs edits.","provider":"","effort":"","external_issue_source":"linear","external_issue_id":"ENG-1","external_issue_role":"implementation","plan_key":"item","plan_blocked_reason":"Waiting for evidence.","clean_workspace":false}`
	const artifact = `{"type":"request_artifact","project":"project","title":"Missing review file","body":"Please provide the evidence.","recipient":"","task":"","reply_to":"source","depends_on":["prep"],"reuse_workspace_job":"job-1","reference_ids":[],"model":"","category":"implementation","model_reason":"Needs edits.","provider":"","effort":"","external_issue_source":"linear","external_issue_id":"ENG-1","external_issue_role":"implementation","plan_key":"item","plan_blocked_reason":"Waiting for evidence.","clean_workspace":false}`
	read := func(row string) (runtimeapi.Result, error) {
		t.Helper()
		raw := `{"text":"","actions":[` + work + `,` + row + `],"attachments":[]}`
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return r.readResult(context.Background(), dir, req)
	}
	out, err := read(artifact)
	if err != nil || len(out.Actions) != 2 {
		t.Fatalf("stray fields rejected the result: %+v %v", out, err)
	}
	queued, request := out.Actions[0], out.Actions[1]
	if queued.Type != "queue_work_item" || queued.PlanKey != "item" || queued.PlanBlockedReason != "Waiting for evidence." || len(queued.DependsOn) != 1 || queued.DependsOn[0] != "prep" ||
		queued.ReuseWorkspaceJob != "job-1" || queued.Category != "implementation" || queued.ModelReason != "Needs edits." ||
		queued.ExternalIssueSource != "linear" || queued.ExternalIssueID != "ENG-1" || queued.ExternalIssueRole != "implementation" {
		t.Fatalf("companion work row changed: %+v", queued)
	}
	if request.Type != "request_artifact" || request.Project != "project" || request.ReplyTo != "source" || request.PlanKey != "item" ||
		request.Title != "Missing review file" || request.Body != "Please provide the evidence." || request.Recipient != "" || request.Task != "" ||
		len(request.DependsOn) != 0 || request.ReuseWorkspaceJob != "" || request.Category != "" || request.ModelReason != "" ||
		request.ExternalIssueSource != "" || request.ExternalIssueID != "" || request.ExternalIssueRole != "" || request.PlanBlockedReason != "" {
		t.Fatalf("unused artifact request fields kept: %+v", request)
	}
	for _, title := range []string{"", strings.Repeat("x", 250), strings.Repeat("x", 251)} {
		// An oversized title is rejected for its row by the service plan path.
		out, err = read(strings.Replace(artifact, `"title":"Missing review file"`, `"title":"`+title+`"`, 1))
		if err != nil || len(out.Actions) != 2 || out.Actions[1].Title != title || out.Actions[0].Title != "Blocked item" {
			t.Fatalf("title of %d bytes: %+v %v", len(title), out, err)
		}
	}
	for _, tc := range []struct{ name, from, to string }{
		{"redirected recipient", `"recipient":""`, `"recipient":"another-agent"`},
		{"other project", `"project":"project"`, `"project":"other"`},
		{"task target", `"task":""`, `"task":"other-task"`},
		{"missing source", `"reply_to":"source"`, `"reply_to":""`},
		{"missing plan row", `"plan_key":"item"`, `"plan_key":""`},
		{"empty body", `"body":"Please provide the evidence."`, `"body":" "`},
		{"references", `"reference_ids":[]`, `"reference_ids":["0b4f6a8e-1c2d-4e3f-8a9b-0c1d2e3f4a5b"]`},
		{"model routing", `"model":""`, `"model":"other-model"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := read(strings.Replace(artifact, tc.from, tc.to, 1)); validationCode(err) != "role_action_not_allowed" {
				t.Fatalf("got %v, want role_action_not_allowed", err)
			}
		})
	}
	req.ArtifactRecovery = false
	if _, err = read(artifact); validationCode(err) != "role_action_not_allowed" {
		t.Fatalf("request without capability: %v", err)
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
