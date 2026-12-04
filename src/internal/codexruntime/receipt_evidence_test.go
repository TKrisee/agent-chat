package codexruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestReceiptEvidenceNativeNoToolsReply(t *testing.T) {
	r, req, dir := setup(t)
	req.Role, req.AgentID, req.Kind, req.ProjectID, req.TaskID = "worker", "fixture-worker", runtimeapi.ReceiptEvidenceReplyKind, "project", ""
	req.Context = []runtimeapi.Message{{ID: "question", Sender: "project-owner", Role: "po", Text: "Confirm original stored size."}, {ID: "original", Sender: "service", Role: "system", Text: "Stored original has 18 bytes."}}
	path := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", path)
	t.Setenv("FAKE_RESULT", `{"text":"The exact stored original has 18 bytes.","actions":[],"attachments":[]}`)
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems==0 and .properties.attachments.maxItems==0`)
	if _, err := r.Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	bytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(bytes)
	for _, want := range []string{"--sandbox\nread-only", "--disable\nshell_tool", "--ignore-user-config", "--disable\napps", `web_search="disabled"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing native isolation flag %q", want)
		}
	}
	if strings.Contains(text, "--cd\n"+req.Workspace) {
		t.Fatal("worker clarification entered an existing workspace")
	}
}

func TestReceiptEvidenceNativeScopesExactOfferedFile(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "review", "project", "task"
	req.IndependentReviewIsolation = true
	const file = "1c12dd7a-bdbf-4def-b4d2-48c701cb6a92"
	req.ReceiptEvidenceFiles = []string{file}
	raw := `{"text":"","attachments":[],"actions":[{"type":"request_receipt_evidence","title":"","project":"project","recipient":"","task":"","body":"sha256","reply_to":"original","depends_on":[],"reuse_workspace_job":"","reference_ids":["` + file + `"]}]}`
	schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties.type.enum | index("request_receipt_evidence") != null`)
	schemaCheck(t, newJobSchema(req), `.properties.actions.items.required | index("reference_ids") != null`)
	t.Setenv("FAKE_RESULT", raw)
	if _, err := r.Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := readRaw(t, req, strings.Replace(raw, "sha256", "How does the mix sound?", 1)); err == nil {
		t.Fatal("the model could ask for a fact it cannot verify from stored metadata")
	}
	if _, err := readRaw(t, req, strings.Replace(raw, file, "0b81caf6-c87c-4c8f-b403-6e9a323d5fc2", 1)); err == nil {
		t.Fatal("unoffered source was accepted")
	}
	req.ReceiptEvidenceFiles = nil
	if _, err := readRaw(t, req, raw); err == nil {
		t.Fatal("unmarked review gained clarification capability")
	}
}

func TestReceiptReviewProviderSchemaReservesReferencesForClarification(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "review", "project", "task"
	req.IndependentReviewIsolation = true
	const original = "275538ad-35c0-4208-aa7e-1f656f507a38"
	req.ReceiptEvidenceFiles = []string{original}
	ctx := t.Context()
	schema, err := providerJobSchema(ctx, r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties.actions.items.anyOf | length==2 and
	  (map(select(.properties.type.enum|index("accept_result")))[0] |
	    (.properties|has("reference_ids")|not) and (.required|index("reference_ids")==null) and
	    (.properties.type.enum|index("report_progress")!=null)) and
	  (map(select(.properties.type.enum==["request_receipt_evidence"]))[0].properties.reference_ids |
	    .minItems==1 and .maxItems==1 and (.items.enum==["275538ad-35c0-4208-aa7e-1f656f507a38"]))`)
	if err := validateGeneratedSchema(ctx, r.cfg.JQPath, req, schema); err != nil {
		t.Fatal(err)
	}
	const accepted = `{"text":"","actions":[{"type":"accept_result","project":"project","title":"","body":"","recipient":"","task":"","reply_to":"","depends_on":[],"reuse_workspace_job":""},{"type":"report_progress","project":"project","title":"","body":"Scoped review passed.","recipient":"root","task":"","reply_to":"","depends_on":[],"reuse_workspace_job":""}],"attachments":[]}`
	invalid := strings.Replace(accepted, `"type":"accept_result",`, `"type":"accept_result","reference_ids":["`+original+`"],`, 1)
	for _, tc := range []struct{ name, stored string }{{"current", schema}, {"historical-flat", newJobSchema(req)}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(tc.stored), 0600); err != nil {
				t.Fatal(err)
			}
			for _, wire := range []struct {
				body string
				want int
			}{{invalid, 0}, {accepted, 2}} {
				if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(wire.body), 0600); err != nil {
					t.Fatal(err)
				}
				result, err := r.readResult(ctx, dir, req)
				if wire.want == 0 {
					if err != errRoleAction || len(result.Actions) != 0 {
						t.Fatalf("acceptance gained a reference or partially applied: %+v %v", result, err)
					}
				} else if err != nil || len(result.Actions) != wire.want {
					t.Fatalf("valid review result failed: %+v %v", result, err)
				}
			}
		})
	}
}
