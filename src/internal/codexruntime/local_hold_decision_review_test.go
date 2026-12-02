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

func TestLocalHoldDecisionReviewNativeIsolation(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	const evidence = "a552eb9f-c530-4c51-b5ea-d66c34710a10"
	req.Role, req.AgentID, req.Kind, req.ProjectID, req.TaskID = "root", "root", runtimeapi.LocalHoldDecisionReviewKind, "project", "parent"
	req.LocalHoldDecisionRefs = []string{evidence}
	req.Context = []runtimeapi.Message{{ID: evidence, Sender: "po", Role: "po", Text: "Can Desktop Support confirm the scoped audit disposition?"}}
	schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties.type.enum == ["request_approval"] and .properties.actions.maxItems == 1 and .properties.attachments.maxItems == 0 and
	 .properties.text.enum == [""] and
	 (.properties.actions.items.properties | .task.enum == [""] and .depends_on.maxItems == 0 and .project.enum == ["project"] and .recipient.enum == ["","operator"] and (.reply_to.enum|length) == 1)`)
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	result := fmt.Sprintf(`{"text":"","actions":[{"type":"request_approval","project":"project","title":"Scoped audit","body":"Can Desktop Support provide the scoped audit?","recipient":"","task":"","reply_to":%q,"depends_on":[]}],"attachments":[]}`, evidence)
	t.Setenv("FAKE_RESULT", result)
	got, err := r.Execute(context.Background(), req)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].ReplyTo != evidence {
		t.Fatalf("unexpected result %+v: %v", got, err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent\n", "\n--disable\nmulti_agent_v2\n", "\nproject_doc_max_bytes=0\n", "\n--disable\nshell_tool\n", "\nweb_search=\"disabled\"\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	for _, bad := range []string{
		strings.Replace(result, "request_approval", "delegate", 1),
		strings.Replace(result, evidence, "a552eb9f-c530-4c51-b5ea-d66c34710a12", 1),
		strings.Replace(result, `"text":""`, `"text":"Private text."`, 1),
		strings.Replace(result, `"task":""`, `"task":"parent"`, 1),
		strings.Replace(result, `"depends_on":[]`, `"depends_on":["other"]`, 1),
	} {
		if _, err := readRaw(t, req, bad); err == nil {
			t.Fatal("out-of-scope result accepted")
		}
	}
}
