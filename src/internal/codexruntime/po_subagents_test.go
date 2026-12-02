package codexruntime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPOReadbackGuidance(t *testing.T) {
	for _, kind := range []string{"assignment", "po_continue", "po_followup", "review", "operator_message"} {
		t.Run(kind, func(t *testing.T) {
			guide := prompt(runtimeapi.Request{Role: "po", Kind: kind})
			for _, want := range []string{"assign an authorized worker to read it", "exact relevant excerpts", "stable identifiers and source links", "verify the receipt before assigning dependent work"} {
				if !strings.Contains(guide, want) {
					t.Errorf("missing PO worker readback guidance %q", want)
				}
			}
		})
	}
}

func TestPOReadbackBytesReachNativePrompt(t *testing.T) {
	r, req, dir := setup(t)
	req.Role, req.Kind = "po", "review"
	const text = "READ-17 revision 5\nReady under exact evidence."
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	req.Context = []runtimeapi.Message{{ID: "receipt", Role: "worker", Attachments: []runtimeapi.AttachmentRef{{
		ID: "evidence", Name: "tracker-readback.txt", MediaType: "text/plain",
		InlineText: &runtimeapi.AttachmentText{SHA256: digest, Text: text},
	}}}}
	before := fingerprint(req)
	req.Context[0].Attachments[0].InlineText.Text += "changed"
	if fingerprint(req) == before {
		t.Fatal("inline evidence omitted from native request identity")
	}
	req.Context[0].Attachments[0].InlineText.Text = text
	t.Setenv("FAKE_RESULT", `{"text":"Read the supplied evidence.","actions":[],"attachments":[]}`)
	if _, err := r.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(filepath.Join(dir, "input"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`message="receipt"`, `attachment="evidence"`, digest, strconv.Quote(text), "quoted data"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing verified prompt input %q", want)
		}
	}
}
