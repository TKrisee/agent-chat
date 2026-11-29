package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerReferenceCapabilityAndResult(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "task"}
	old := fingerprint(req)
	c := exec.Command("jq", "-e", `.properties.actions.items.properties|has("reference_ids")|not`)
	c.Stdin = strings.NewReader(newJobSchema(req))
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	req.ReferenceSelection = true
	if fingerprint(req) == old || !strings.Contains(prompt(req), "reference_ids") {
		t.Fatal("capability not bound or described")
	}
	c = exec.Command("jq", "-e", `.properties.actions.items.properties.reference_ids | .maxItems==32 and (has("uniqueItems")|not)`)
	c.Stdin = strings.NewReader(newJobSchema(req))
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		ids    string
		action string
		ok     bool
	}{
		{`["10e9a60c-f130-437e-b608-4e0fc40dbcd5"]`, "queue_work_item", true},
		{`["10e9a60c-f130-437e-b608-4e0fc40dbcd5","10e9a60c-f130-437e-b608-4e0fc40dbcd5"]`, "queue_work_item", false},
		{`["bad"]`, "queue_work_item", false},
		{`["10e9a60c-f130-437e-b608-4e0fc40dbcd5"]`, "report_progress", false},
	} {
		raw := `{"text":"","actions":[{"type":"` + tc.action + `","project":"alpha","title":"Work","body":"Brief","recipient":"worker","reference_ids":` + tc.ids + `}],"attachments":[]}`
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := r.readResult(context.Background(), dir, req)
		if (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
		if tc.ok && len(out.Actions[0].ReferenceIDs) != 1 {
			t.Fatal("lost ID")
		}
	}
	req.FastHandoff = true
	if referenceSelectionAllowed(req) || strings.Contains(prompt(req), "reference_ids") {
		t.Fatal("fast mode exposed references")
	}
}

type definiteReferenceGateError struct{}

func (definiteReferenceGateError) Error() string           { return "fixture reference invalid" }
func (definiteReferenceGateError) PermanentNoLaunch() bool { return true }

func TestPermanentReferenceGatePersistsNoLaunch(t *testing.T) {
	r, req, _ := setup(t)
	ctx := runtimeapi.WithStartGate(context.Background(), func(func() error) error { return definiteReferenceGateError{} })
	_, err := r.Execute(ctx, req)
	var definite interface{ PermanentNoLaunch() bool }
	if !errors.As(err, &definite) || !definite.PermanentNoLaunch() {
		t.Fatalf("definite gate error lost: %v", err)
	}
	if launchCount(t) != 0 {
		t.Fatal("native process launched")
	}
	_, state, err := r.Recover(context.Background(), req)
	if err != nil || state != runtimeapi.NotStarted {
		t.Fatalf("no-launch proof: %v %v", state, err)
	}
}
