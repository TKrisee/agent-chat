package codexruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootFileHandoffNativeResult(t *testing.T) {
	req := runtimeapi.Request{Role: "root", Kind: "operator_message", RootFileHandoffProject: "alpha"}
	schemaCheck(t, newJobSchema(req), `.properties.actions | .maxItems == 1 and .items.properties.project.enum == ["alpha"] and .items.properties.type.enum == ["handoff_evidence"] and .items.properties.reference_ids.minItems == 1 and (.items.properties.reference_ids.items.pattern | contains("4[0-9a-f]")) and .items.properties.title.enum == [""] and .items.properties.recipient.enum == [""] and .items.properties.task.enum == [""] and .items.properties.reply_to.enum == [""] and .items.properties.depends_on.maxItems == 0 and .items.additionalProperties == false and (.items.properties | has("replan_from_task") | not) and (.items.required | index("replan_from_task") == null)`)
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		target string
		pinned string
		ok     bool
	}{
		{"alpha", "alpha", true},
		{"different", "alpha", false},
		{"alpha", "", false},
	} {
		req.RootFileHandoffProject = tc.pinned
		raw := fmt.Sprintf(`{"text":"","actions":[{"type":"handoff_evidence","project":%q,"title":"","recipient":"","body":"Original reference.","reference_ids":["10e9a60c-f130-437e-b608-4e0fc40dbcd5"]}],"attachments":[]}`, tc.target)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := runner.readResult(context.Background(), dir, req)
		if (err == nil) != tc.ok || tc.ok && len(result.Actions[0].ReferenceIDs) != 1 {
			t.Fatalf("target %q, pin %q, err=%v", tc.target, tc.pinned, err)
		}
	}
}

func TestRootFileHandoffNativeImages(t *testing.T) {
	id := "10e9a60c-f130-437e-b608-4e0fc40dbcd5"
	image := filepath.Join(t.TempDir(), id+".png")
	req := runtimeapi.Request{Role: "po", Kind: "po_evidence", Context: []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{
		{ID: id, Path: image},
		{ID: id, Path: filepath.Join(t.TempDir(), id)},
		{ID: id, Path: filepath.Join(t.TempDir(), "unrecognized.png")},
	}}}}
	args := poEvidenceImageArgs(req)
	if len(args) != 1 || args[0] != "--image="+image {
		t.Fatalf("unexpected native image arguments: %v", args)
	}
	req.Kind = "assignment"
	if args := poEvidenceImageArgs(req); len(args) != 0 {
		t.Fatalf("ordinary assignment gained native image inputs: %v", args)
	}
}
