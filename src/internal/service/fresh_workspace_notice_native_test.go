//go:build darwin || linux

package service

import (
	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFreshWorkspaceNoticeInNativePrompt(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, root); err != nil {
		t.Fatal(err)
	}
	if err = s.write(func(tx *sql.Tx) error {
		a, e := getAgent(tx, po)
		if e != nil {
			return e
		}
		return s.queuePOWorkItem(tx, job{Project: "alpha", Task: parent, Kind: "po_followup"}, a, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Fresh", Body: "Inspect"})
	}); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim %v", err)
	}
	captureRunner := &freshNoticeRunner{}
	if err = s.runJob(context.Background(), captureRunner, *j); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	script := filepath.Join(tmp, "fake-codex")
	capture := filepath.Join(tmp, "prompt")
	fake := `#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; output="$1"; fi; shift; done
cat > "$PROMPT_CAPTURE"
printf '%s' '{"text":"ok","actions":[],"attachments":[]}' > "$output"
`
	if err = os.WriteFile(script, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROMPT_CAPTURE", capture)
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(tmp, "native"), CodexPath: script, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Execute(context.Background(), captureRunner.request); err != nil {
		t.Fatal(err)
	}
	prompt, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"App-managed fresh workspace allocation", j.ID, j.Task, parent, worker, j.Request.Workspace} {
		if !strings.Contains(string(prompt), part) {
			t.Fatalf("native prompt omitted %q", part)
		}
	}
}
