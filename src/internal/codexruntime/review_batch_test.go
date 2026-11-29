package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewBatchNativeContract(t *testing.T) {
	dir := t.TempDir()
	req := runtimeapi.Request{Role: "po", Kind: "po_review_batch", ProjectID: "alpha", TaskID: "a", Workspace: dir, ReviewBatch: []runtimeapi.ReviewBatchItem{{JobID: "one", TaskID: "a", ReceiptID: "r1"}, {JobID: "two", TaskID: "b", ReceiptID: "r2"}}}
	schema := newJobSchema(req)
	if !strings.Contains(schema, `"enum":["accept_result","report","request_approval","hold_task"]`) || !strings.Contains(schema, `"attachments":{"type":"array","maxItems":0`) {
		t.Fatal("batch schema not restricted")
	}
	base := fingerprint(req)
	req.ReviewBatch[1].ReceiptID = "changed"
	if fingerprint(req) == base {
		t.Fatal("receipt not fingerprinted")
	}
	req.ReviewBatch[1].ReceiptID = "r2"
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		action, task string
		bad          bool
	}{{"accept_result", "a", false}, {"report", "b", false}, {"hold_task", "a", false}, {"request_approval", "a", false}, {"report", "other", true}, {"queue_work_item", "a", true}} {
		raw := fmt.Sprintf(`{"text":"","actions":[{"type":%q,"project":"alpha","title":"","body":"body","recipient":"","task":%q}],"attachments":[]}`, tc.action, tc.task)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := runner.readResult(context.Background(), dir, req)
		if (err != nil) != tc.bad {
			t.Fatalf("%s/%s: %v", tc.action, tc.task, err)
		}
	}
}
