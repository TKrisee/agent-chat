package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPOApprovalDenialAckPreservesAttachmentsWithoutTools(t *testing.T) {
	r, req, tmp := setup(t)
	r.setupState.Source = "managed"
	req.Kind, req.Role, req.POApprovalDenialAck = "approval_denied", "po", true
	file := filepath.Join(req.Workspace, "existing.txt")
	if err := os.WriteFile(file, []byte("existing evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_ARGS", filepath.Join(tmp, "args"))
	t.Setenv("FAKE_RESULT", `{"text":"Acknowledged.","actions":[],"attachments":[{"path":"existing.txt","name":"existing.txt","media_type":"text/plain"}]}`)
	canonical, err := filepath.EvalSymlinks(file)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Execute(context.Background(), req)
	if err != nil || len(result.Attachments) != 1 || result.Attachments[0].Path != canonical {
		t.Fatalf("existing evidence: %+v %v", result.Attachments, err)
	}
	data, err := os.ReadFile(filepath.Join(tmp, "args"))
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nshell_tool\n", "\n--disable\nmulti_agent_v2\n", "\nweb_search=\"disabled\"\n", "\nproject_doc_max_bytes=0\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing native argument %q", want)
		}
	}
}

func TestPOApprovalDenialAckRejectsRoleValidActions(t *testing.T) {
	_, req, _ := setup(t)
	req.Role, req.Kind, req.POApprovalDenialAck = "po", "approval_denied", true
	for _, action := range []string{"request_approval", "hold_task"} {
		raw := `{"text":"Acknowledged.","actions":[{"type":"` + action + `","project":"","title":"Reopen choice","body":"Approve this anyway","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
		if _, err := readRaw(t, req, raw); err != errRoleAction {
			t.Errorf("%s denial acknowledgment validation: %v", action, err)
		}
	}
}
