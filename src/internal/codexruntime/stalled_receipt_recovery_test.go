package codexruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStalledReceiptRecoveryOffersOnlySupportedDisposition(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind = "po", "review"
	req.IndependentReviewIsolation = true
	const receipt = "9a7b6c5d-1111-4111-8111-111111111111"
	req.Context = []runtimeapi.Message{{ID: receipt, Sender: "worker-exact", Role: "worker"}}
	ordinary, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, ordinary, `.properties.actions.items.properties.type.enum | index("hold_task")!=null`)
	req.StalledReceiptRecovery = runtimeapi.StalledReceiptRecoveryStandard
	standard, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, standard, `.properties |
	  .actions.maxItems==2 and .attachments.maxItems==0 and
	  (.actions.items.properties.type.enum|sort)==["accept_result","report","report_progress"]`)
	if err := validateGeneratedSchema(t.Context(), r.cfg.JQPath, req, standard); err != nil {
		t.Fatal(err)
	}
	req.StalledReceiptRecovery = runtimeapi.StalledReceiptRecoveryPrivate
	req.ReceiptRevision = &runtimeapi.ReceiptRevisionOffer{ReceiptID: receipt, WorkerID: "worker-exact", IssueID: "FX-7"}
	private, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, private, `.properties |
	  .attachments.maxItems==0 and
	  (.actions.anyOf[0].items.anyOf | map(.properties.type.enum[])|sort)==["accept_result","report"] and
	  (.actions.anyOf[0].items.anyOf | all(.properties.recipient.enum==[""])) and
	  (.actions.anyOf[1] | .minItems==1 and .maxItems==1 and .items.properties.type.enum==["request_receipt_revision"])`)
	if err := validateGeneratedSchema(t.Context(), r.cfg.JQPath, req, private); err != nil {
		t.Fatal(err)
	}
	prompt := jobPrompt(req, false)
	if !strings.Contains(prompt, "leave actions empty") || !strings.Contains(prompt, "Do not request a hold") ||
		!strings.Contains(prompt, "A text-only summary will not reach the worker") ||
		!strings.Contains(prompt, "If evidence cannot establish a specific correction, defer in text") {
		t.Fatal("prompt does not offer a scoped plain deferral")
	}
	const accept = `{"type":"accept_result","project":"project","title":"","body":"","recipient":"","task":"","reply_to":"","depends_on":[],"reuse_workspace_job":""}`
	const revision = `{"type":"request_receipt_revision","body":"Keep the process identifier stable after domain reload."}`
	wire := func(text, actions string) string {
		return `{"text":"` + text + `","actions":[` + actions + `],"attachments":[]}`
	}
	for name, tc := range map[string]struct {
		stored, raw string
		want        bool
	}{
		"no action deferral": {private, wire("Evidence lacks a stable lifetime on managed reload.", ""), true},
		"private acceptance": {private, wire("", accept), true},
		"offer revision":     {private, wire("", revision), true},
		"hold":               {private, wire("", strings.Replace(accept, "accept_result", "hold_task", 1)), false},
		"progress alone":     {private, wire("", strings.Replace(accept, "accept_result", "report_progress", 1)), false},
		"root report":        {private, wire("", accept+","+strings.Replace(strings.Replace(accept, "accept_result", "report", 1), `"recipient":""`, `"recipient":"root"`, 1)), false},
		"empty response":     {private, wire("", ""), false},
		"older journal":      {ordinary, wire("Source unavailable", ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{"schema.json": tc.stored, "result.json": tc.raw} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := r.readResult(t.Context(), dir, req)
			if (err == nil) != tc.want {
				t.Fatalf("unexpected recovered review result %+v: %v", result, err)
			}
		})
	}
}
