package codexruntime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestNewJobActionSchema(t *testing.T) {
	for _, tc := range []struct{ role, kind, filter string }{
		{"po", "assignment", `(.properties.actions.items.properties.type.enum | index("resolve_hold")) == null and (.properties.actions.items.properties.type.enum | index("queue_work_item")) != null and (.properties.actions.items.properties.type.enum | index("create_one_shot_worker")) != null`},
		{"po", "po_continue", `(.properties.actions.items.properties.type.enum | index("resolve_hold")) == null and (.properties.actions.items.properties.type.enum | index("report_progress")) != null`},
		{"po", "scope_review", `.properties.actions.items.properties.type.enum == ["post_group"]`},
		{"po", "operator_message", `.properties.actions.items.properties.type.enum == ["request_approval"]`},
		{"po", "project_message", `.properties.actions.maxItems == 0`},
		{"po", "approval_denied", `.properties.actions.maxItems == 0`},
		{"po", "po_evidence", `.properties.actions.maxItems == 0`},
		{"root", "approval_denied", `.properties.actions.maxItems == 0`},
		{"worker", "project_message", `.properties.actions.maxItems == 0`},
		{"root", "task_blocked", `.properties.actions.items.properties.type.enum == ["request_approval","resolve_hold"]`},
		{"root", "operator_message", `(.properties.actions.items.properties.type.enum | index("resolve_hold")) == null and (.properties.actions.items.properties.type.enum | index("handoff_evidence")) != null and (.properties.actions.items.properties.type.enum | index("delegate")) != null`},
	} {
		t.Run(tc.role+"/"+tc.kind, func(t *testing.T) {
			schema := newJobSchema(runtimeapi.Request{Role: tc.role, Kind: tc.kind})
			cmd := exec.Command("jq", "-e", `(`+tc.filter+`) and ((.properties.actions.items.required|sort)==(.properties.actions.items.properties|keys|sort))`)
			cmd.Stdin = strings.NewReader(schema)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("schema check: %v %s", err, out)
			}
		})
	}
}

func TestAuthorizedOperatorHoldSchema(t *testing.T) {
	req := runtimeapi.Request{Role: "root", Kind: "operator_message", AllowOperatorResolveHold: true}
	cmd := exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum | index("resolve_hold")) != null and (.properties.actions.items.properties.type.enum | index("handoff_evidence")) != null`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema check: %v %s", err, out)
	}
}

func TestDelegateOnlyReplyField(t *testing.T) {
	for _, req := range []runtimeapi.Request{
		{Role: "root", Kind: "scope_decision", ProjectID: "alpha", TaskID: "task"},
		{Role: "root", Kind: "task_blocked", ProjectID: "alpha", TaskID: "task", LocalHoldSupervisor: true},
	} {
		cmd := exec.Command("jq", "-e", `.properties.actions.items.properties.reply_to.type == "string" and (.properties.actions.items.properties.reply_to | has("enum") | not)`)
		cmd.Stdin = strings.NewReader(newJobSchema(req))
		if err := cmd.Run(); err != nil {
			t.Fatalf("delegate reply field: %v", err)
		}
		if !strings.Contains(prompt(req), "app attaches it only if the recipient can read it") {
			t.Fatal("missing recipient visibility guidance")
		}
	}
}

func TestReportRecoverySchemaAndFingerprint(t *testing.T) {
	request := runtimeapi.Request{Role: "po", Kind: "po_followup"}
	ordinary := newJobSchema(request)
	oldFingerprint := fingerprint(request)
	request.ReportOnly = true
	if fingerprint(request) == oldFingerprint {
		t.Fatal("report-only intent must bind the receipt")
	}
	for _, tc := range []struct{ schema, filter string }{
		{newJobSchema(request), `.properties.actions.items.properties.type.enum == ["report"]`},
		{ordinary, `(.properties.actions.items.properties.type.enum | index("queue_work_item")) != null`},
	} {
		cmd := exec.Command("jq", "-e", tc.filter)
		cmd.Stdin = strings.NewReader(tc.schema)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("schema: %v %s", err, out)
		}
	}
}

func TestPOIntakeSchemaAndLegacyFingerprint(t *testing.T) {
	req := runtimeapi.Request{ID: "id", AgentID: "po", Role: "po", ProjectID: "alpha", Kind: "project_message", Workspace: t.TempDir(), Instructions: "inspect"}
	ordinary := fingerprint(req)
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	req.POIntake = true
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	if fingerprint(req) == ordinary {
		t.Fatal("intake capability must be bound to journal")
	}
	cmd := exec.Command("jq", "-e", `.properties.actions.items.properties.type.enum == ["propose_work"] and .properties.actions.maxItems == 1 and (.properties.attachments | has("maxItems") | not)`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("intake schema: %s %v", out, err)
	}
	req.Role = "worker"
	if validate(req) == nil {
		t.Fatal("worker intake accepted")
	}
	req.Role = "po"
	req.TaskID = "existing"
	if validate(req) == nil {
		t.Fatal("task-bound intake accepted")
	}
}

func TestReuseWorkspaceJobResult(t *testing.T) {
	workspace := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", Workspace: workspace}
	for _, tc := range []struct {
		action, reference string
		wantError         bool
	}{
		{"queue_work_item", "prior-job", false},
		{"queue_worker", "prior-job", true},
		{"queue_work_item", "", false},
	} {
		raw := fmt.Sprintf(`{"text":"","actions":[{"type":%q,"project":"alpha","title":"Work","body":"Work","recipient":"worker","reuse_workspace_job":%q}],"attachments":[]}`, tc.action, tc.reference)
		if err := os.WriteFile(filepath.Join(workspace, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := runner.readResult(context.Background(), workspace, req)
		if (err != nil) != tc.wantError {
			t.Fatalf("%s: %v", tc.action, err)
		}
		if err == nil && result.Actions[0].ReuseWorkspaceJob != tc.reference {
			t.Fatal("reference not preserved")
		}
	}
}

func TestPOIntakeReplyAttachments(t *testing.T) {
	workspace := t.TempDir()
	file := filepath.Join(workspace, "reply.txt")
	if err := os.WriteFile(file, []byte("reply"), 0600); err != nil {
		t.Fatal(err)
	}
	req := runtimeapi.Request{Role: "po", Kind: "project_message", ProjectID: "alpha", Workspace: workspace, POIntake: true}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		name, actions string
		wantError     bool
	}{
		{"ordinary reply", `[]`, false},
		{"proposal with attachment", `[{"type":"propose_work","project":"alpha","title":"Work","body":"Do work","recipient":""}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"text":"reply","actions":%s,"attachments":[{"path":%q,"name":"reply.txt","media_type":"text/plain"}]}`, tc.actions, file)
			if err := os.WriteFile(filepath.Join(workspace, "result.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := runner.readResult(context.Background(), workspace, req)
			if (err != nil) != tc.wantError {
				t.Fatalf("readResult error = %v", err)
			}
			if !tc.wantError && len(result.Attachments) != 1 {
				t.Fatalf("attachments = %d", len(result.Attachments))
			}
		})
	}
}

func TestChildReceiptRecoverySchema(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "po_followup"}
	ordinary := fingerprint(req)
	req.ChildReceiptOnly = true
	if fingerprint(req) == ordinary {
		t.Fatal("receipt intent not bound")
	}
	cmd := exec.Command("jq", "-e", `.properties.actions.items.properties.type.enum == ["accept_result","report","report_progress"]`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, out)
	}
}

func TestParentPlanningSchema(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "po_followup", TaskID: "parent"}
	original := fingerprint(req)
	req.ParentPlanning = true
	if fingerprint(req) == original {
		t.Fatal("parent planning intent not bound")
	}
	cmd := exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum|index("accept_result"))==null and (.properties.actions.items.properties.type.enum|index("report"))!=null and (.properties.actions.items.properties.type.enum|index("queue_work_item"))!=null`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, output)
	}
	if !strings.Contains(prompt(req), "do not accept them again") {
		t.Fatal("missing parent guidance")
	}
	req.ParentPlanning = false
	req.ChildReceiptOnly = true
	cmd = exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum|index("accept_result"))!=null`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if err := cmd.Run(); err != nil {
		t.Fatal("child review lost accept_result")
	}
}
