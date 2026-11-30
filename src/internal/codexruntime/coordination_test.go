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

func TestCoordinationScopedSchemasAndResults(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	cases := []struct {
		req         runtimeapi.Request
		filter, raw string
		ok          bool
	}{
		{runtimeapi.Request{Role: "root", Kind: "root_coordination", ProjectID: "alpha", TaskID: "parent"}, `.properties.actions.items.properties.type.enum==["answer_po_decision"] and .properties.actions.maxItems==1 and .properties.attachments.maxItems==0`, `{"text":"","actions":[{"type":"answer_po_decision","project":"alpha","title":"","body":"fresh_allocation","recipient":"","task":"parent"}],"attachments":[]}`, true},
		{runtimeapi.Request{Role: "root", Kind: "root_coordination", ProjectID: "alpha", TaskID: "parent"}, `true`, `{"text":"","actions":[{"type":"answer_po_decision","project":"alpha","title":"","body":"fresh_allocation","recipient":"","task":"foreign"}],"attachments":[]}`, false},
		{runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", POCoordination: true}, `(.properties.actions.items.properties.type.enum|index("request_root_decision"))!=null`, `{"text":"","actions":[{"type":"request_root_decision","project":"alpha","title":"Work","body":"Exact brief","recipient":"worker","reuse_workspace_job":"old"},{"type":"queue_work_item","project":"alpha","title":"Other","body":"Independent","recipient":"other"}],"attachments":[]}`, true},
		{runtimeapi.Request{Role: "po", Kind: "po_hold_investigation", ProjectID: "alpha", TaskID: "parent"}, `(.properties.actions.items.properties.type.enum|index("request_root_decision"))==null`, `{"text":"","actions":[{"type":"request_root_decision","project":"alpha","title":"Work","body":"Brief","recipient":"worker"}],"attachments":[]}`, false},
		{runtimeapi.Request{Role: "po", Kind: "po_coordination", ProjectID: "alpha", TaskID: "parent"}, `.properties.actions.items.properties.type.enum==["queue_work_item"] and .properties.actions.maxItems==1 and .properties.attachments.maxItems==0`, `{"text":"","actions":[{"type":"queue_work_item","project":"alpha","title":"Work","body":"Exact brief","recipient":"worker","reuse_workspace_job":"old"}],"attachments":[]}`, false},
	}
	for _, tc := range cases {
		c := exec.Command("jq", "-e", tc.filter)
		c.Stdin = strings.NewReader(newJobSchema(tc.req))
		if err := c.Run(); err != nil {
			t.Fatalf("schema: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := r.readResult(context.Background(), dir, tc.req)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.req.Kind, err)
		}
	}
}

func TestCoordinationCapabilityPreservesLegacyRequest(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent"}
	old := fingerprint(req)
	schema := newJobSchema(req)
	c := exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum|index("request_root_decision"))==null`)
	c.Stdin = strings.NewReader(schema)
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt(req), "use request_root_decision") {
		t.Fatal("legacy prompt gained capability")
	}
	req.POCoordination = true
	if fingerprint(req) == old || !strings.Contains(prompt(req), "use request_root_decision") {
		t.Fatal("capability not journal-bound or guided")
	}
	for _, special := range []func(*runtimeapi.Request){func(r *runtimeapi.Request) { r.ReportOnly = true }, func(r *runtimeapi.Request) { r.ParentHoldProgressReview = true }, func(r *runtimeapi.Request) { r.ChildHoldReview = true }, func(r *runtimeapi.Request) { r.ChildReceiptOnly = true }, func(r *runtimeapi.Request) { r.ParentPlanning = true }, func(r *runtimeapi.Request) { r.FastHandoff = true }, func(r *runtimeapi.Request) { r.POIntake = true }} {
		x := req
		special(&x)
		if coordinationRequestAllowed(x) || strings.Contains(prompt(x), "use request_root_decision") {
			t.Fatal("restricted turn exposed coordination")
		}
		c := exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum|index("request_root_decision"))==null`)
		c.Stdin = strings.NewReader(newJobSchema(x))
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
	}
}
