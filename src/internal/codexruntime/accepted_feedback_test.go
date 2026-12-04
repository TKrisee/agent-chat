package codexruntime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestNativeAcceptedFeedbackContract(t *testing.T) {
	dir := t.TempDir()
	req := runtimeapi.Request{Role: "po", ProjectID: "alpha", Kind: runtimeapi.AcceptedReportFeedbackKind, Workspace: dir}
	schema := exec.Command("jq", "-e", `
		.properties.actions.maxItems==1 and
		.properties.actions.items.properties.type.enum==["request_product_choice"] and
		(.properties.actions.items.required | index("reference_ids")!=null and index("product_choice")!=null) and
		.properties.attachments.maxItems==0
	`)
	schema.Stdin = strings.NewReader(newJobSchema(req))
	if output, err := schema.CombinedOutput(); err != nil {
		t.Fatalf("accepted report feedback schema: %v %s", err, output)
	}
	const original = "7ba3ce80-3da5-4c0c-8e96-e18c3a95af2a"
	const proposed = `{"text":"The revisions need a selection.","actions":[{"type":"request_product_choice",
		"project":"alpha","title":"Layout","body":"Which do you prefer?","recipient":"","task":"","reply_to":"","depends_on":[],
		"reference_ids":["` + original + `"],"product_choice":{"mode":"single","min_selections":1,"max_selections":1,
		"options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}}],"attachments":[]}`
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(proposed), 0600); err != nil {
		t.Fatal(err)
	}
	r := Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	result, err := r.readResult(context.Background(), dir, req)
	if err != nil || len(result.Actions) != 1 || len(result.Actions[0].ReferenceIDs) != 1 || result.Actions[0].ReferenceIDs[0] != original {
		t.Fatalf("native choice did not survive validation: %v", err)
	}
	req.Kind = runtimeapi.AcceptedReportFeedbackAnswerKind
	if _, err := r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("the answer turn emitted another question")
	}
	req.Kind = "po_evidence"
	if _, err := r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("ordinary PO evidence gained a choice capability")
	}
}

func TestNativeAcceptedFeedbackLocalReadOnlyRoute(t *testing.T) {
	for _, kind := range []string{runtimeapi.AcceptedReportFeedbackKind, runtimeapi.AcceptedReportFeedbackAnswerKind} {
		t.Run(kind, func(t *testing.T) {
			r, req, dir := setup(t)
			r.setupState.Source = "managed"
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", kind, "project", ""
			req.Provider, req.ProviderID, req.ProviderPort = "agentchat-local", "local:01234567-89ab-4cde-8fab-0123456789ab", 9124
			const id = "a552eb9f-c530-4c51-b5ea-d66c34710a10"
			image := filepath.Join(dir, id+".png")
			req.Context = []runtimeapi.Message{{ID: id, Sender: "root", Role: "root", Text: "Exact accepted evidence.",
				Attachments: []runtimeapi.AttachmentRef{{ID: id, Path: image, Name: "test.png", MediaType: "image/png"}}}}
			argsPath := filepath.Join(dir, "args")
			t.Setenv("FAKE_ARGS", argsPath)
			t.Setenv("FAKE_RESULT", `{"text":"The feedback is recorded.","actions":[],"attachments":[]}`)
			if _, err := r.Execute(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatal(err)
			}
			args := "\n" + string(data) + "\n"
			for _, want := range []string{"http://127.0.0.1:9124/v1", `requires_openai_auth=false`,
				"\n--sandbox\nread-only\n", "\n--disable\nshell_tool\n", "\nweb_search=\"disabled\"\n",
				"\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent_v2\n", "--image=" + image} {
				if !strings.Contains(args, want) {
					t.Fatalf("local evidence launch missing %q in %s", want, args)
				}
			}
			req.Kind = "po_evidence"
			if validate(req) == nil {
				t.Fatal("ordinary PO evidence gained provider authorization")
			}
		})
	}
}
