package codexruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestIsolatedPOProgressDoesNotExposeParentTask(t *testing.T) {
	req := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "assignment", ProjectID: "into-the-rot",
		TaskID: "f22c8a5a-4462-48cc-9745-d001a9865879", IsolatedDirectAssignment: true, InitialProjectPlan: true}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems==1 and
		(.properties.actions.items.properties | keys)==["body","type"] and
		.properties.actions.items.properties.type.enum==["report_progress"]`)
	// The failed live result echoed its already-bound task and legacy
	// placeholders. The new strict shape excludes that entire old object.
	const oldWire = `{"text":"No verified ready rows.","actions":[{"type":"report_progress","project":"into-the-rot","title":"Planning blocked","body":"No ready rows were supplied.","recipient":"root","task":"f22c8a5a-4462-48cc-9745-d001a9865879","reply_to":"","depends_on":[]}],"attachments":[]}`
	if got, err := readContractRaw(t, req, oldWire); !errors.Is(err, errActionContractShape) || len(got.Actions) != 0 {
		t.Fatalf("new contract accepted old invalid wire result: %+v %v", got, err)
	}
	const fresh = `{"text":"","actions":[{"type":"report_progress","body":"No verified ready rows were supplied."}],"attachments":[]}`
	got, err := readContractRaw(t, req, fresh)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Task != "" || got.Actions[0].Project != req.ProjectID {
		t.Fatalf("ready-row blocker lost its authenticated context: %+v %v", got, err)
	}
	r := Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	dir := t.TempDir()
	for name, content := range map[string]string{"schema.json": legacyJobSchema(req), "result.json": oldWire} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err = r.readResult(context.Background(), dir, req)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Task != req.TaskID {
		t.Fatalf("old native journal was reinterpreted: %+v %v", got, err)
	}
}

func TestMixedPOReportKeepsTaskAvailableOnlyForSnapshotTransfer(t *testing.T) {
	req := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "po_followup", ProjectID: "fixture", TaskID: "parent"}
	r := Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	ctx := context.Background()
	schema, err := providerJobSchema(ctx, r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties.actions.items.anyOf |
		(([.[]|select(.properties.type.enum | index("report_progress"))][0].properties | has("task") | not) and
		([.[]|select(.properties.type.enum | index("transfer_snapshot_work"))][0].properties.task.minLength == 1))`)
	if err := validateGeneratedSchema(ctx, r.cfg.JQPath, req, schema); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(schema), 0600); err != nil {
		t.Fatal(err)
	}
	const wire = `{"text":"","actions":[{"type":"report_progress","project":"fixture","title":"","body":"Progress.","recipient":"root","task":"parent","reply_to":"","depends_on":[]},{"type":"transfer_snapshot_work","project":"fixture","title":"","body":"","recipient":"worker","task":"exact-child","reply_to":"","depends_on":[]}],"attachments":[]}`
	for _, tc := range []struct {
		raw          string
		wantRejected bool
	}{
		{wire, false},
		{strings.Replace(wire, `"task":"parent"`, `"task":"foreign"`, 1), true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := r.readResult(ctx, dir, req)
		if tc.wantRejected {
			if !errors.Is(err, errRoleAction) || len(got.Actions) != 0 {
				t.Fatalf("foreign task was not rejected atomically: %+v %v", got, err)
			}
		} else if err != nil || len(got.Actions) != 2 || got.Actions[0].Task != "" || got.Actions[1].Task != "exact-child" {
			t.Fatalf("ordinary report affected legitimate transfer: %+v %v", got, err)
		}
	}
}

func TestPOReportProjectionDoesNotAddTransferToDecisionOnlyTurn(t *testing.T) {
	req := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "po_followup", ProjectID: "fixture", TaskID: "parent", PODecisionAssignment: true}
	schema, err := providerJobSchema(context.Background(), "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties.actions.items.properties | .task.enum==[""] and
		(.type.enum | index("transfer_snapshot_work")) == null`)
}
