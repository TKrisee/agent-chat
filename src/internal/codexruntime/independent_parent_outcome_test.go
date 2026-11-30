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
	for _, payload := range []string{
		`{"text":"","actions":[{"type":"hold_task","project":"alpha","title":"","body":"Hold","recipient":""}],"attachments":[]}`,
		`{"text":"","actions":[],"attachments":[{"path":"fixture.txt","name":"fixture","media_type":"text/plain"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(req.Workspace, "result.json"), []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.readResult(context.Background(), req.Workspace, req); err == nil {
			t.Fatal("invalid action accepted")
		}
	}
	valid := `{"text":"","actions":[
	{"type":"report_progress","project":"alpha","title":"","body":"Planned the next scope","recipient":"root","external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"planning"},
	{"type":"queue_work_item","project":"foreign","title":"Invalid","body":"Use prohibited routing","recipient":"worker","model":"fixture","depends_on":["blocker"],"reference_ids":["fixture"],"external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"implementation"},
	{"type":"queue_work_item","project":"alpha","title":"Next","body":"Do work","recipient":"worker","external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"implementation"}
	],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(req.Workspace, "result.json"), []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := r.readResult(context.Background(), req.Workspace, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Actions) != 3 || result.Actions[0].ExternalIssueRole != "planning" || result.Actions[1].Model != "fixture" || len(result.Actions[1].DependsOn) != 1 || len(result.Actions[1].ReferenceIDs) != 1 || result.Actions[2].Project != "alpha" {
		t.Fatalf("independent rows or their original metadata were lost: %+v", result.Actions)
	}
	req.ParentPlanning = true
	if err := validate(req); err == nil {
		t.Fatal("planning accepted")
	}
}
