package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependentPOContinuationProfile(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "po_followup", "alpha", "child"
	legacy := fingerprint(req)
	req.IndependentPOContinuationIsolation = true
	if fingerprint(req) == legacy {
		t.Fatal("capability missing from fingerprint")
	}
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	req.ReportOnly = true
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(newJobSchema(req), `"queue_work_item"`) {
		t.Fatal("report-only dispatch allowed")
	}
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"No report available.","actions":[],"attachments":[]}`)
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
		t.Fatal("native helper enabled")
	}
	req.Kind, req.ReportOnly = "po_hold_investigation", false
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(newJobSchema(req), `"actions":{"type":"array","maxItems":0`) {
		t.Fatal("investigation may not change hold")
	}
	req.Role = "worker"
	if err := validate(req); err == nil {
		t.Fatal("worker accepted")
	}
	req.Role, req.Kind, req.ParentPlanning = "po", "po_followup", true
	if err := validate(req); err == nil {
		t.Fatal("parent planning accepted")
	}
}
