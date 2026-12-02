package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLocalHoldAnswerAssessmentNativeIsolation(t *testing.T) {
	for _, role := range []string{"po", "root"} {
		t.Run(role, func(t *testing.T) { verifyLocalHoldAnswerAssessmentNativeIsolation(t, role) })
	}
}

func verifyLocalHoldAnswerAssessmentNativeIsolation(t *testing.T, role string) {
	t.Helper()
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Role, req.AgentID, req.Kind, req.ProjectID, req.TaskID = role, role, runtimeapi.LocalHoldAnswerAssessmentKind, "project", "parent"
	req.Context = []runtimeapi.Message{{ID: "a552eb9f-c530-4c51-b5ea-d66c34710a10", Sender: "service", Role: "system", Text: "Operator approved; scoped read-only audit disposition is unknown."}}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 0 and .properties.attachments.maxItems == 0 and .properties.text.minLength == 1`)
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"The answer supplies a disposition. The records still need to be located.","actions":[],"attachments":[]}`)
	got, err := r.Execute(context.Background(), req)
	if err != nil || !strings.Contains(got.Text, "still need") {
		t.Fatalf("unexpected assessment %+v: %v", got, err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--disable\nshell_tool\n", "\nweb_search=\"disabled\"\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent_v2\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(args, "\n--enable\nmulti_agent_v2\n") {
		t.Fatal("assessment enabled native helpers")
	}
	for _, bad := range []string{
		`{"text":"","actions":[],"attachments":[]}`,
		`{"text":"Release requested.","actions":[{"type":"resolve_hold","project":"project","title":"","body":"Proceed","recipient":"","task":"parent","reply_to":"","depends_on":[]}],"attachments":[]}`,
	} {
		if _, err := readRaw(t, req, bad); err == nil {
			t.Fatal("out-of-scope assessment accepted")
		}
	}
}
