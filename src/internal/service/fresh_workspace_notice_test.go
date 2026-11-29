package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

type freshNoticeRunner struct {
	request runtimeapi.Request
	calls   int
}

func TestFreshWorkspaceNoticeDoesNotRewriteLegacyRequest(t *testing.T) {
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
		return s.queuePOWorkItem(tx, job{Project: "alpha", Task: parent, Kind: "po_followup"}, a, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Legacy", Body: "Inspect"})
	}); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err = s.db.Exec(`DELETE FROM fresh_workspace_notices WHERE job_id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	runner := &freshNoticeRunner{}
	if err = s.runJob(context.Background(), runner, *j); err != nil {
		t.Fatal(err)
	}
	if runner.calls != 1 || runner.request.Instructions != j.Request.Instructions {
		t.Fatal("legacy request instructions changed")
	}
}

func (r *freshNoticeRunner) Execute(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
	r.calls++
	r.request = req
	return runtimeapi.Result{Text: "Completed."}, nil
}
func (*freshNoticeRunner) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	return runtimeapi.Result{}, runtimeapi.NotStarted, nil
}

func TestFreshWorkspaceNoticeAfterPreparation(t *testing.T) {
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
		return s.queuePOWorkItem(tx, job{Project: "alpha", Task: parent, Kind: "po_followup"}, a, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Fresh phase", Body: "Inspect"})
	}); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %v", err)
	}
	if strings.Contains(j.Request.Instructions, "App-managed fresh workspace allocation") {
		t.Fatal("notice appeared before preparation")
	}
	runner := &freshNoticeRunner{}
	if err = s.runJob(context.Background(), runner, *j); err != nil {
		t.Fatal(err)
	}
	if runner.calls != 1 {
		t.Fatalf("starts=%d", runner.calls)
	}
	for _, part := range []string{"App-managed fresh workspace allocation", j.ID, `project "alpha"`, j.Task, parent, worker, `"Worker"`, j.Request.Workspace, "not a retained-workspace reuse reservation", "process activity, mounts and free space"} {
		if !strings.Contains(runner.request.Instructions, part) {
			t.Fatalf("missing %q", part)
		}
	}
	var notice string
	if err = s.db.QueryRow(`SELECT notice FROM fresh_workspace_notices WHERE job_id=?`, j.ID).Scan(&notice); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runner.request.Instructions, notice) {
		t.Fatal("native request lacks persisted notice")
	}
}
