package codexruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestReceiptRevisionIsStandaloneAndBoundToOriginalAuthor(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind = "po", "review"
	req.IndependentReviewIsolation = true
	const receipt = "9a7b6c5d-1111-4111-8111-111111111111"
	const worker = "sample-worker"
	req.Context = []runtimeapi.Message{{ID: receipt, Sender: worker, Role: "worker", Text: "Here is the submitted sample."}}
	unmarked := req
	req.ReceiptRevision = &runtimeapi.ReceiptRevisionOffer{ReceiptID: receipt, WorkerID: worker, IssueID: "FX-7"}
	req.ReceiptEvidenceFiles = []string{"9a7b6c5d-2222-4222-8222-222222222222"}
	ctx := t.Context()
	projected, err := providerJobSchema(ctx, r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, projected, `.properties.actions.anyOf as $a |
	 ($a[0].items.anyOf | any(.[] .properties.type.enum[]; .=="request_receipt_evidence")) and
	 ($a[0].items.anyOf | any(.[] .properties.type.enum[]; .=="accept_result")) and
	 ($a[1] | .minItems==1 and .maxItems==1 and
	   (.items.required|sort)==["body","type"] and .items.properties.type.enum==["request_receipt_revision"])`)
	if err := validateGeneratedSchema(ctx, r.cfg.JQPath, req, projected); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jobPrompt(req, false), "FX-7") || fingerprint(req) == fingerprint(unmarked) {
		t.Fatal("original issue or native intent binding was lost")
	}
	const action = `{"type":"request_receipt_revision","body":"Correct the measured width to the verified value."}`
	wire := func(actions, attachments string) string {
		return `{"text":"","actions":[` + actions + `],"attachments":[` + attachments + `]}`
	}
	t.Setenv("FAKE_RESULT", wire(action, ""))
	result, err := r.Execute(ctx, req)
	if err != nil || len(result.Actions) != 1 || !runtimeapi.ReceiptRevisionActionValid(result.Actions[0], req.ProjectID) {
		t.Fatalf("valid exact revision unavailable: %+v %v", result, err)
	}
	if _, state, err := r.Recover(ctx, req); err != nil || state != runtimeapi.Completed {
		t.Fatalf("did not recover the exact journal without replay: %v %v", state, err)
	}
	for name, payload := range map[string]string{
		"sibling":             wire(action+","+action, ""),
		"upload":              wire(action, `{"name":"unrelated.txt","path":"unrelated.txt","media_type":"text/plain"}`),
		"worker selection":    wire(strings.Replace(action, `"body":`, `"recipient":"another-worker","body":`, 1), ""),
		"empty correction":    wire(`{"type":"request_receipt_revision","body":" "}`, ""),
		"foreign project":     wire(strings.Replace(action, `"body":`, `"project":"another-project","body":`, 1), ""),
		"workspace selection": wire(strings.Replace(action, `"body":`, `"reuse_workspace_job":"another-job","body":`, 1), ""),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for name, payload := range map[string]string{"schema.json": projected, "result.json": payload} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.readResult(ctx, dir, req); err == nil {
				t.Fatal("unexpected admission of malformed or widened request")
			}
		})
	}
	oldSchema, err := providerJobSchema(ctx, r.cfg.JQPath, unmarked)
	if err != nil || strings.Contains(oldSchema, runtimeapi.RequestReceiptRevisionAction) {
		t.Fatalf("unmarked old schema gained a revision: %v", err)
	}
	bad := req
	bad.ReceiptRevision = &runtimeapi.ReceiptRevisionOffer{ReceiptID: receipt, WorkerID: "different-worker", IssueID: "FX-7"}
	if err := validate(bad); err == nil {
		t.Fatal("foreign worker could be offered")
	}
}
