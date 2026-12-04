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
