package codexruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestParentReportCanNominateOnlyPinnedManagedReferences(t *testing.T) {
	workspace := t.TempDir()
	managed := t.TempDir()
	reviewed := filepath.Join(managed, "reviewed")
	unrelated := filepath.Join(managed, "unrelated")
	if err := os.WriteFile(unrelated, []byte("Unrelated operator file"), 0600); err != nil {
		t.Fatal(err)
	}
	req := runtimeapi.Request{
		Role: "po", Kind: "po_followup", ProjectID: "alpha", TaskID: "parent",
		Workspace: workspace, ParentPlanning: true,
		Context: []runtimeapi.Message{{
			ID: "worker-receipt", Role: "worker",
			Attachments: []runtimeapi.AttachmentRef{{ID: "asset", Path: reviewed, Name: "candidate.png", MediaType: "image/png"}},
		}},
	}
	if !strings.Contains(prompt(req), "Leave attachments empty when the evidence is already on accepted child reports") {
		t.Fatal("parent did not receive managed evidence forwarding guidance")
	}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, test := range []struct {
		name, path, filename, mime string
		ok                         bool
	}{
		{"exact", reviewed, "candidate.png", "image/png", true},
		{"unrelated", unrelated, "candidate.png", "image/png", false},
		{"renamed", reviewed, "not-the-pinned-name.png", "image/png", false},
		{"changed-MIME", reviewed, "candidate.png", "image/jpeg", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"text":"","actions":[{"type":"report","project":"alpha","title":"Review","body":"Reviewed the worker receipt.","recipient":"root"}],"attachments":[{"path":%q,"name":%q,"media_type":%q}]}`, test.path, test.filename, test.mime)
			if err := os.WriteFile(filepath.Join(workspace, "result.json"), []byte(payload), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := runner.readResult(context.Background(), workspace, req)
			if (err == nil) != test.ok {
				t.Fatalf("result validation: %v", err)
			}
			if test.ok && (len(result.Attachments) != 1 || result.Attachments[0].Path != reviewed) {
				t.Fatalf("did not preserve the managed reference: %#v", result.Attachments)
			}
		})
	}
}
