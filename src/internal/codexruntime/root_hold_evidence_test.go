package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootHoldEvidenceNativeRejectsApprovalAndPromptsBodyLimit(t *testing.T) {
	req := runtimeapi.Request{Role: "root", Kind: runtimeapi.LocalHoldAnswerAssessmentKind,
		ProjectID: "project", TaskID: "held"}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 0 and .properties.attachments.maxItems == 0`)
	raw := `{"text":"The external requirement needs a choice.","actions":[{"type":"request_approval","project":"project","title":"Choose the retained export","body":"Approve the exact revised export boundary.","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
	if _, err := readRaw(t, req, raw); err == nil {
		t.Fatal("evidence assessment accepted an approval request")
	}
	req.Kind = "task_blocked"
	if !strings.Contains(prompt(req), "at most 4096 UTF-8 bytes") {
		t.Fatal("Root hold resolution lacks the native byte-limit instruction")
	}
}
