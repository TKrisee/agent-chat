package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestWorkspaceStorageObservesChangesWithoutFollowingSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "large"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "shared")); err != nil {
		t.Fatal(err)
	}
	before, err := sampleWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if before.total != 3 {
		t.Fatalf("baseline charged symlink: %d", before.total)
	}
	if err = os.WriteFile(filepath.Join(root, "existing"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "new"), []byte("new!"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := sampleWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	report := workspaceReport(before, after, false, true)
	if report.Total != 11 || len(report.Changed) != 2 || report.Changed[0].Path != "existing" || report.Changed[1].Path != "new" {
		t.Fatalf("report %+v", report)
	}
	again, err := sampleWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if got := workspaceReport(after, again, false, true); len(got.Changed) != 0 {
		t.Fatalf("reuse baseline %+v", got)
	}
}

type storageRunner struct{ called, completed bool }

func (r *storageRunner) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	return runtimeapi.Result{}, runtimeapi.NotStarted, nil
}
func (r *storageRunner) Execute(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
	r.called = true
	if err := os.WriteFile(filepath.Join(req.Workspace, "large.bin"), make([]byte, 2*1024*1024), 0600); err != nil {
		return runtimeapi.Result{}, err
	}
	select {
	case <-ctx.Done():
		if r.completed {
			return runtimeapi.Result{Text: "completed evidence"}, nil
		}
		return runtimeapi.Result{}, ctx.Err()
	case <-time.After(20 * time.Second):
		return runtimeapi.Result{}, errors.New("monitor did not cancel")
	}
}
func TestWorkspaceBudgetPrelaunchAndRunning(t *testing.T) {
	for _, tc := range []struct{ preexisting, completed bool }{{true, false}, {false, false}, {false, true}} {
		preexisting := tc.preexisting
		t.Run(fmt.Sprint("preexisting=", preexisting, " completed=", tc.completed), func(t *testing.T) {
			s, task, po, worker := continuationFixture(t)
			defer s.Close()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, root); err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.Exec(`INSERT INTO workspace_budgets VALUES('alpha',1)`); err != nil {
				t.Fatal(err)
			}
			source := newID()
			if err = s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`UPDATE tasks SET status='queued',owner_id=? WHERE id=?`, worker, task); e != nil {
					return e
				}
				if e := addMessage(tx, source, po, worker, "po", "work", "alpha", task); e != nil {
					return e
				}
				a, e := getAgent(tx, worker)
				if e != nil {
					return e
				}
				return s.enqueue(tx, a, "alpha", task, source, "work", "work")
			}); err != nil {
				t.Fatal(err)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil {
				t.Fatalf("claim %v", err)
			}
			if _, err = s.prepareWorkWorkspace("alpha", j.ID, j.Request.Workspace); err != nil {
				t.Fatal(err)
			}
			if preexisting {
				if err = os.WriteFile(filepath.Join(j.Request.Workspace, "before.bin"), make([]byte, 2*1024*1024), 0600); err != nil {
					t.Fatal(err)
				}
			}
			runner := &storageRunner{completed: tc.completed}
			if err = s.runJob(context.Background(), runner, *j); err != nil {
				t.Fatal(err)
			}
			var status, diagnostic string
			if err = s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil {
				t.Fatal(err)
			}
			if preexisting {
				if runner.called || status != "pending" {
					t.Fatalf("prelaunch called=%v status=%s", runner.called, status)
				}
			} else if tc.completed {
				if !runner.called || status != "completed" {
					t.Fatalf("completed result lost: called=%v status=%s diagnostic=%s", runner.called, status, diagnostic)
				}
			} else if !runner.called || status != "uncertain" {
				t.Fatalf("running called=%v status=%s", runner.called, status)
			}
			if !tc.completed && !strings.Contains(diagnostic, "Workspace budget exceeded") {
				t.Fatalf("diagnostic %q", diagnostic)
			}
			var workspace string
			var total int64
			var limited bool
			if err = s.db.QueryRow(`SELECT workspace_path,total_bytes,limited FROM workspace_storage_reports WHERE job_id=?`, j.ID).Scan(&workspace, &total, &limited); err != nil {
				t.Fatal(err)
			}
			if workspace != j.Request.Workspace || total != 2*1024*1024 || !limited {
				t.Fatalf("report workspace=%q total=%d limited=%v", workspace, total, limited)
			}
		})
	}
}
func TestWorkspaceBudgetSettings(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO projects(id,name,po_id,workspace) VALUES('atlas','atlas','po','/tmp/atlas')`); err != nil {
		t.Fatal(err)
	}
	post := func(value string) int {
		r := httptest.NewRequest("POST", "/", strings.NewReader(url.Values{"limit_mib": {value}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.SetPathValue("id", "atlas")
		w := httptest.NewRecorder()
		s.setWorkspaceBudget(w, r)
		return w.Code
	}
	if post("-1") != 400 || post("5") != 204 {
		t.Fatal("budget validation")
	}
	if n, e := s.workspaceBudget("atlas"); e != nil || n != 5*1024*1024 {
		t.Fatalf("budget %d %v", n, e)
	}
	if post("") != 204 {
		t.Fatal("clear failed")
	}
	if n, e := s.workspaceBudget("atlas"); e != nil || n != 0 {
		t.Fatalf("cleared budget %d %v", n, e)
	}
}
