package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlockedParentReviewKeepsNativeScopesNarrow(t *testing.T) {
	r, req, tmp := setup(t)
	r.setupState.Source = "managed"
	req.Kind, req.Role, req.IndependentReviewIsolation, req.BlockedParentReceiptReview = "review", "po", true, true
	schemaCheck(t, newJobSchema(req), `(.properties.actions.items.properties.type.enum|sort) == ["accept_result","report","report_progress"]`)
	argsPath := filepath.Join(tmp, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"Read the exact receipt.","actions":[],"attachments":[]}`)
	if _, err := r.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nshell_tool\n", "\n--disable\nmulti_agent_v2\n", "\nweb_search=\"disabled\"\n", "\nproject_doc_max_bytes=0\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	raw := `{"text":"","actions":[{"type":"request_approval","project":"project","title":"Question","body":"Authorize additional work?","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
	if _, err := readRaw(t, req, raw); err != errRoleAction {
		t.Fatalf("blocked-parent review accepted out-of-scope operator request: %v", err)
	}
}
