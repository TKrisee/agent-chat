package codexruntime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyChildReusePlanningShape(t *testing.T) {
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq unavailable")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{StateDir: filepath.Join(t.TempDir(), "native"), CodexPath: exe, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"text":"","actions":[{"type":"accept_result","project":"alpha","title":"Review","body":"Accept","recipient":""},{"type":"report","project":"alpha","title":"Report","body":"Reviewed","recipient":""},{"type":"queue_work_item","project":"alpha","title":"Follow-up","body":"Next","recipient":"other","category":"routine_checks","reuse_workspace_job":"11111111-1111-4111-8111-111111111111"}],"attachments":[{"path":"/managed/a","name":"A","media_type":"text/html"},{"path":"/managed/b","name":"B","media_type":"text/markdown"},{"path":"/old/local","name":"C","media_type":"text/markdown"}]}`
	if !r.IsLegacyChildReusePlanning(context.Background(), []byte(payload), "alpha", "worker") {
		t.Fatal("exact rejected batch not recognized")
	}
	for _, bad := range []string{strings.Replace(payload, `"type":"queue_work_item"`, `"type":"stop_project"`, 1), strings.Replace(payload, `"project":"alpha"`, `"project":"foreign"`, 1), strings.Replace(payload, `"media_type":"text/html"`, `"media_type":"application/octet-stream"`, 1), strings.Replace(payload, `"reuse_workspace_job":"11111111-1111-4111-8111-111111111111"`, `"reuse_workspace_job":""`, 1)} {
		if r.IsLegacyChildReusePlanning(context.Background(), []byte(bad), "alpha", "worker") {
			t.Fatal("accepted invalid historical shape")
		}
	}
}
