package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestIndependentReviewIsolationNativeProfile(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "review", "alpha", "child"
	legacy := fingerprint(req)
	req.IndependentReviewIsolation = true
	if fingerprint(req) == legacy {
		t.Fatal("isolation is absent from native request identity")
	}
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"Unable to accept without a missing source.","actions":[],"attachments":[]}`)
	if _, err := r.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent\n", "\n--disable\nmulti_agent_v2\n", "\n--cd\n" + req.Workspace + "\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing native option %q", want)
		}
	}
	if strings.Contains(args, "\n--enable\nmulti_agent_v2\n") {
		t.Fatal("native helper enabled")
	}
	schema := newJobSchema(req)
	if strings.Contains(schema, `"queue_work_item"`) || strings.Contains(schema, `"create_worker"`) || !strings.Contains(schema, `"hold_task"`) || !strings.Contains(schema, `"request_approval"`) {
		t.Fatal("independent review action scope incorrect")
	}
	if !strings.Contains(prompt(req), "do not dispatch work") {
		t.Fatal("receipt-only guidance absent")
	}
}

func TestIndependentReviewIsolationCapabilityBoundaries(t *testing.T) {
	_, req, _ := setup(t)
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "review", "alpha", "child"
	baseline := fingerprint(req)
	req.IndependentReviewIsolation = true
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	correction := req
	correction.Kind = "po_followup"
	correction.ChildReceiptOnly = true
	if err := validate(correction); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*runtimeapi.Request)
	}{
		{"worker", func(r *runtimeapi.Request) { r.Role = "worker" }}, {"missing task", func(r *runtimeapi.Request) { r.TaskID = "" }}, {"followup without receipt scope", func(r *runtimeapi.Request) { r.Kind = "po_followup" }}, {"model selection", func(r *runtimeapi.Request) { r.ModelSelection = true }}, {"reference selection", func(r *runtimeapi.Request) { r.ReferenceSelection = true }}, {"batch", func(r *runtimeapi.Request) { r.ReviewBatch = []runtimeapi.ReviewBatchItem{{TaskID: "child"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req
			tc.change(&r)
			if err := validate(r); err == nil {
				t.Fatal("invalid isolated review accepted")
			}
		})
	}
	legacy := req
	legacy.IndependentReviewIsolation = false
	if fingerprint(legacy) != baseline {
		t.Fatal("absent capability changed legacy identity")
	}
}

func TestIndependentReviewIsolationRejectsDispatch(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "review", "alpha", "child"
	req.IndependentReviewIsolation = true
	for _, tc := range []struct {
		name, action string
		allowed      bool
	}{
		{"precise blocker", `[]`, true},
		{"hold", `[{"type":"hold_task","project":"alpha","title":"","body":"Missing input","recipient":""}]`, true},
		{"queue", `[{"type":"queue_work_item","project":"alpha","title":"Next","body":"Do work","recipient":"worker"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"text":"","actions":` + tc.action + `,"attachments":[]}`
			if err := os.WriteFile(filepath.Join(req.Workspace, "result.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := r.readResult(context.Background(), req.Workspace, req)
			if (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v err=%v", tc.allowed, err)
			}
		})
	}
}
