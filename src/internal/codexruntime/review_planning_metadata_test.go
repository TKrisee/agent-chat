package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryReviewPreservesInvalidPlanningMetadataForScopedServiceRejection(t *testing.T) {
	dir := t.TempDir()
	raw := `{"text":"","actions":[{"type":"accept_result","project":"alpha","title":"","body":"","recipient":"worker"},{"type":"report","project":"alpha","title":"","body":"Reviewed","recipient":""},{"type":"queue_work_item","project":"alpha","title":"Next","body":"Do it","recipient":"worker","model":"model-x","provider":"local:x","effort":"high"}],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	req := runtimeapi.Request{Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", Workspace: dir, ModelSelection: true}
	result, err := runner.readResult(context.Background(), dir, req)
	if err != nil || len(result.Actions) != 3 {
		t.Fatalf("ordinary review result: %v actions=%d", err, len(result.Actions))
	}
	a := result.Actions[2]
	if a.Model != "model-x" || a.Provider != "local:x" || a.Effort != "high" {
		t.Fatalf("planning metadata was not preserved: %+v", a)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*runtimeapi.Request)
	}{
		{"receipt only", func(r *runtimeapi.Request) { r.ChildReceiptOnly = true }},
		{"child hold", func(r *runtimeapi.Request) { r.ChildHoldReview = true }},
		{"report only", func(r *runtimeapi.Request) { r.ReportOnly = true }},
		{"wrong role", func(r *runtimeapi.Request) { r.Role = "worker" }},
		{"model selection unavailable", func(r *runtimeapi.Request) { r.ModelSelection = false }},
		{"batch", func(r *runtimeapi.Request) { r.ReviewBatch = []runtimeapi.ReviewBatchItem{{TaskID: "child"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req
			tc.mutate(&r)
			if _, err := runner.readResult(context.Background(), dir, r); err == nil {
				t.Fatal("restricted turn accepted work metadata")
			}
		})
	}
	invalidReceipt := strings.Replace(raw, `"type":"accept_result"`, `"type":"accept_result","model":"model-x"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(invalidReceipt), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("receipt action accepted model selection")
	}
	guidance := prompt(req)
	if !strings.Contains(guidance, "leave model, provider and effort empty") || !strings.Contains(guidance, "accept_result and report") {
		t.Fatal("review guidance missing scoped instructions")
	}
}
