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

func TestNativeProductChoiceSchemaAndResult(t *testing.T) {
	root := runtimeapi.Request{AgentID: "root", Role: "root", Kind: "operator_message"}
	answer := runtimeapi.Request{AgentID: "root", Role: "root", Kind: runtimeapi.RootProductChoiceAnswerKind}
	for _, tc := range []struct {
		req    runtimeapi.Request
		filter string
	}{
		{root, `.properties.actions.items | (.required | index("product_choice") != null) and (.properties.type.enum | index("request_product_choice") != null) and (.properties.product_choice.anyOf[1].properties.options.items.required == ["id","label"])`},
		{answer, `.properties.actions.maxItems == 0 and .properties.attachments.maxItems == 0`},
		{runtimeapi.Request{Role: "worker", Kind: "work"}, `.properties.actions.items.properties | has("product_choice") | not`},
	} {
		c := exec.Command("jq", "-e", tc.filter)
		c.Stdin = strings.NewReader(newJobSchema(tc.req))
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("schema for %s: %v %s", tc.req.Kind, err, out)
		}
	}
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	document := `{"text":"","actions":[{"type":"request_product_choice","project":"alpha","title":"Preview","body":"Which view?","recipient":"","task":"","reply_to":"","depends_on":[],"product_choice":{"mode":"single","min_selections":1,"max_selections":1,"options":[{"id":"side","label":"Side: angled, honest"},{"id":"front","label":"Front view"}]}}],"attachments":[]}`
	read := func(req runtimeapi.Request, raw string) (runtimeapi.Result, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return runner.readResult(context.Background(), dir, req)
	}
	out, err := read(root, document)
	if err != nil || len(out.Actions) != 1 || out.Actions[0].ProductChoice == nil ||
		out.Actions[0].ProductChoice.Options[0].Label != "Side: angled, honest" {
		t.Fatalf("native choice lost explicit metadata: %v %+v", err, out)
	}
	if _, err := read(answer, document); err == nil {
		t.Fatal("choice callback allowed an action")
	}
	if _, err := read(root, strings.Replace(document, "request_product_choice", "request_approval", 1)); err == nil {
		t.Fatal("choice metadata converted an ordinary approval")
	}
	if _, err := read(root, strings.Replace(document, `"mode":"single"`, `"mode":"single","selected_ids":["front"]`, 1)); err == nil {
		t.Fatal("provider forged an operator selection")
	}
}

func TestProductAnswerEvidenceUsesOnlyPinnedImages(t *testing.T) {
	id := "d571ed78-5b8e-4a65-8e53-ef4f6e5670c4"
	dir := t.TempDir()
	path := filepath.Join(dir, id+".png")
	req := runtimeapi.Request{Role: "po", Kind: runtimeapi.LocalHoldAnswerAssessmentKind, ProductAnswerEvidence: true,
		Context: []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: id, Path: path}}}}}
	if got := poEvidenceImageArgs(req); len(got) != 1 || got[0] != "--image="+path {
		t.Fatalf("image not offered: %v", got)
	}
	req.ProductAnswerEvidence = false
	if got := poEvidenceImageArgs(req); len(got) != 0 {
		t.Fatalf("unscoped assessment exposed image: %v", got)
	}
	req.ProductAnswerEvidence = true
	req.Context[0].Attachments[0].Path = filepath.Join(dir, "unrelated.png")
	if got := poEvidenceImageArgs(req); len(got) != 0 {
		t.Fatalf("unmatched image path exposed: %v", got)
	}
	req.Context[0].Attachments[0].Path = id + ".png"
	if got := poEvidenceImageArgs(req); len(got) != 0 {
		t.Fatalf("relative image path exposed: %v", got)
	}
}
