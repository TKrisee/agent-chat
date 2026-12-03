package codexruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestNativeProductQuestionAndIndependentPlanning(t *testing.T) {
	const report = "2ab303e0-1f91-4ff2-a017-270d1f24ff08"
	const file = "9b7586d2-4794-42af-a4df-f88c11745247"
	dir := t.TempDir()
	req := runtimeapi.Request{Role: "po", ProjectID: "alpha", TaskID: "parent", Kind: "po_followup",
		Workspace: dir, ParentPlanning: true, InitialProjectPlan: true, ReferenceSelection: true}
	if !schemaActionOffered(req, runtimeapi.ProductQuestionAction) || !strings.Contains(newJobSchema(req), `"independent_product_report_id"`) {
		t.Fatal("product question not in ordinary planning schema")
	}
	body := fmt.Sprintf(`{"text":"","actions":[
   {"type":"request_product_question","project":"alpha","title":"Choose a concept","body":"Choose A or B.","recipient":"","task":"","reply_to":%q,"depends_on":[],"reference_ids":[%q]},
   {"type":"queue_work_item","project":"alpha","title":"Independent check","body":"Read independently.","recipient":"worker","task":"","reply_to":"","depends_on":[],"reference_ids":[],"independent_product_report_id":%q}
 ],"attachments":[]}`, report, file, report)
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	result, err := runner.readResult(context.Background(), dir, req)
	if err != nil || len(result.Actions) != 2 || result.Actions[0].ReplyTo != report || len(result.Actions[0].ReferenceIDs) != 1 || result.Actions[0].ReferenceIDs[0] != file || result.Actions[1].Type != "queue_work_item" || result.Actions[1].IndependentProductReportID != report {
		t.Fatalf("ordinary question and work decode failed: %+v, %v", result.Actions, err)
	}
	req.ChildReceiptOnly = true
	if _, err = runner.readResult(context.Background(), dir, req); !errors.Is(err, errRoleAction) {
		t.Fatalf("restricted turn accepted product question: %v", err)
	}
}
