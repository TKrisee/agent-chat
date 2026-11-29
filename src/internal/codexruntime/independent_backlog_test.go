package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependentBacklogNativeScope(t *testing.T) {
	req := runtimeapi.Request{Role: "root", Kind: "root_independent_backlog", ProjectID: "alpha"}
	validReq := req
	validReq.ID = "id"
	validReq.AgentID = "root"
	validReq.Workspace = t.TempDir()
	validReq.Instructions = "Assess grant"
	if err := validate(validReq); err != nil {
		t.Fatalf("taskless fallback: %v", err)
	}
	validReq.TaskID = "parent"
	if validate(validReq) == nil {
		t.Fatal("source task must remain external to fallback job")
	}
	c := exec.Command("jq", "-e", `.properties.actions.items.properties.type.enum==["delegate"] and .properties.actions.maxItems==1 and .properties.attachments.maxItems==0`)
	c.Stdin = strings.NewReader(newJobSchema(req))
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt(req), "genuinely distinct") {
		t.Fatal("scope guidance missing")
	}
	dir := t.TempDir()
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for _, tc := range []struct {
		payload string
		ok      bool
	}{
		{`{"text":"","actions":[{"type":"delegate","project":"alpha","title":"Work","body":"Inspect","recipient":""}],"attachments":[]}`, true},
		{`{"text":"Nothing ready","actions":[],"attachments":[]}`, true},
		{`{"text":"","actions":[{"type":"delegate","project":"other","title":"Work","body":"Inspect","recipient":""}],"attachments":[]}`, false},
		{`{"text":"","actions":[{"type":"stop_project","project":"alpha","title":"","body":"","recipient":""}],"attachments":[]}`, false},
		{`{"text":"","actions":[],"attachments":[{"path":"/tmp/x","name":"x","media_type":"text/plain"}]}`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(tc.payload), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := r.readResult(context.Background(), dir, req)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.payload, err)
		}
	}
}
