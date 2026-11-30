package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependentParentOutcomeNativeBoundary(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "po_followup", "alpha", "parent"
	legacy := fingerprint(req)
	req.IndependentParentOutcome = true
	if fingerprint(req) == legacy {
		t.Fatal("missing fingerprint capability")
	}
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	schema := newJobSchema(req)
	if !strings.Contains(schema, `"queue_work_item"`) || !strings.Contains(schema, `"external_issue_source"`) || !strings.Contains(schema, `"attachments":{"type":"array","maxItems":0`) {
		t.Fatal("incorrect schema")
	}
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"No decision.","actions":[],"attachments":[]}`)
	if _, err := r.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent\n", "\n--disable\nmulti_agent_v2\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(args, "\n--enable\nmulti_agent_v2\n") {
		t.Fatal("helper enabled")
	}
	for _, action := range []string{`[{"type":"queue_work_item","project":"alpha","title":"Next","body":"Do work","recipient":"worker"}]`, `[{"type":"hold_task","project":"alpha","title":"","body":"Hold","recipient":""}]`} {
		if err := os.WriteFile(filepath.Join(req.Workspace, "result.json"), []byte(`{"text":"","actions":`+action+`,"attachments":[]}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.readResult(context.Background(), req.Workspace, req); err == nil {
			t.Fatal("invalid action accepted")
		}
	}
	valid := `{"text":"","actions":[{"type":"queue_work_item","project":"alpha","title":"Next","body":"Do work","recipient":"worker","external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"implementation"}],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(req.Workspace, "result.json"), []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.readResult(context.Background(), req.Workspace, req); err != nil {
		t.Fatal(err)
	}
	req.ParentPlanning = true
	if err := validate(req); err == nil {
		t.Fatal("planning accepted")
	}
}
