package service

import (
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestOversizedGeneratedAttachmentCannotCommitReviewActions(t *testing.T) {
	s, j, _, worker, _ := childReviewFixture(t)
	defer s.Close()
	workspace := t.TempDir()
	j.Request.Workspace = workspace
	path := filepath.Join(workspace, "large.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(int64(maxAttachment) + 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: worker}, {Type: "report", Body: "Do not commit"}}, Attachments: []runtimeapi.Attachment{{Path: path, Name: "large.png", MediaType: "image/png"}}}
	if err = s.finish(j, result); err != nil {
		t.Fatal(err)
	}
	var status, diagnostic, childStatus string
	if err = s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, j.Task).Scan(&childStatus); err != nil {
		t.Fatal(err)
	}
	if status != "completed" || diagnostic == "" || childStatus == "completed" {
		t.Fatalf("job=%s diagnostic=%q child=%s", status, diagnostic, childStatus)
	}
	var count int
	if err = s.db.QueryRow(`SELECT count(*) FROM messages WHERE task_id=? AND text='Do not commit'`, j.Task).Scan(&count); err != nil || count != 0 {
		t.Fatalf("report count=%d err=%v", count, err)
	}
}
