package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFastRoutingSchemaAndFingerprint(t *testing.T) {
	root := runtimeapi.Request{Role: "root", Kind: "operator_message"}
	old := fingerprint(root)
	ordinary := newJobSchema(root)
	root.FastRouting = true
	if fingerprint(root) == old {
		t.Fatal("routing not journal bound")
	}
	fast := newJobSchema(root)
	for _, tc := range []struct{ schema, filter string }{{ordinary, `(.properties.actions.items.properties.type.enum|index("fast_delegate"))==null`}, {fast, `(.properties.actions.items.properties.type.enum|index("fast_delegate"))!=null`}} {
		cmd := exec.Command("jq", "-e", tc.filter)
		cmd.Stdin = strings.NewReader(tc.schema)
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(prompt(root), "exact eligible existing assignment") {
		t.Fatal("missing bounded guidance")
	}
	po := runtimeapi.Request{ID: "run", AgentID: "po", Instructions: "continue", Workspace: t.TempDir(), Role: "po", Kind: "po_continue", ProjectID: "alpha", TaskID: "task"}
	before := fingerprint(po)
	po.FastHandoff = true
	if fingerprint(po) == before || validate(po) != nil || strings.Contains(prompt(po), "Native subagents return evidence only") {
		t.Fatalf("fast PO intent not scoped: %v", validate(po))
	}
	po.Kind = "review"
	if validate(po) == nil {
		t.Fatal("fast mode leaked to review")
	}
}
func TestFastDelegateResultRequiresVerifiedMode(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	req := runtimeapi.Request{Role: "root", Kind: "operator_message", FastRouting: true}
	for _, tc := range []struct {
		project, title, body, recipient, task string
		ok                                    bool
	}{{"alpha", "", "continue", "", "task", true}, {"alpha", "title", "continue", "", "task", false}, {"alpha", "", "continue", "worker", "task", false}, {"alpha", "", "continue", "", "", false}} {
		raw := fmt.Sprintf(`{"text":"","actions":[{"type":"fast_delegate","project":%q,"title":%q,"body":%q,"recipient":%q,"task":%q}],"attachments":[]}`, tc.project, tc.title, tc.body, tc.recipient, tc.task)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := runner.readResult(context.Background(), dir, req)
		if (err == nil) != tc.ok {
			t.Fatalf("case %+v err=%v", tc, err)
		}
	}
	req.FastRouting = false
	raw := `{"text":"","actions":[{"type":"fast_delegate","project":"alpha","title":"","body":"continue","recipient":"","task":"task"}],"attachments":[]}`
	os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600)
	if _, err := runner.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("unverified routing accepted")
	}
}

func TestFastHandoffStrictPlanningShape(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	req := runtimeapi.Request{ID: "id", AgentID: "po", Role: "po", Kind: "po_continue", ProjectID: "alpha", TaskID: "task", Workspace: dir, Instructions: "continue", FastHandoff: true}
	cmd := exec.Command("jq", "-e", `.properties.actions.maxItems==1 and .properties.actions.items.properties.type.enum==["queue_work_item"] and .properties.attachments.maxItems==0`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	action := `{"type":"queue_work_item","project":"alpha","title":"Work","body":"Do work","recipient":"worker"}`
	for _, tc := range []struct {
		actions, attachments string
		ok                   bool
	}{{`[]`, `[]`, true}, {`[` + action + `]`, `[]`, true}, {`[` + action + `,` + action + `]`, `[]`, false}, {`[{"type":"report_progress","project":"alpha","title":"","body":"update","recipient":""}]`, `[]`, false}, {`[]`, `[{"path":"/tmp/file","name":"file","media_type":"text/plain"}]`, false}} {
		raw := `{"text":"","actions":` + tc.actions + `,"attachments":` + tc.attachments + `}`
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := runner.readResult(context.Background(), dir, req)
		if (err == nil) != tc.ok {
			t.Fatalf("case %+v err=%v", tc, err)
		}
	}
}
