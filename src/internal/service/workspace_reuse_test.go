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

func TestWorkspaceReuse(t *testing.T) {
	for _, tc := range []struct {
		name, fence string
		ok          bool
	}{{"same owner", "", true}, {"foreign worker", "worker", false}, {"stopped", "stop", false}, {"source uncertain", "uncertain", false}, {"active hold", "hold", false}, {"competing work", "busy", false}, {"multiple attempts", "multi", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, parent, child, worker := parentReportFixture(t)
			defer s.Close()
			if _, err := s.db.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, parent); err != nil {
				t.Fatal(err)
			}
			var source, po string
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='work'`, child).Scan(&source); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, source)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, root); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO project_workspace_jobs(job_id,path,created) VALUES(?,?,1)`, source, path); err != nil {
				t.Fatal(err)
			}
			if tc.fence == "stop" {
				_, _ = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
			}
			if tc.fence == "uncertain" {
				_, _ = s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, source)
			}
			if tc.fence == "hold" {
				if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, parent); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fence == "busy" {
				if _, err := s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE task_id=? AND kind='review'`, child); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fence == "multi" {
				newSource := newID()
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newSource, po, worker, "po", "second attempt", "alpha", child)
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,task_id,?,'work','completed',request,0 FROM jobs WHERE id=?`, newID(), newSource, source); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fence == "worker" {
				worker = newID()
				if _, err := s.db.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, worker, "Other"); err != nil {
					t.Fatal(err)
				}
			}
			j := job{ID: newID(), Project: "alpha", Task: parent, Kind: "po_followup"}
			action := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Next phase", Body: "Continue within scope", ReuseWorkspaceJob: source}
			err = s.write(func(tx *sql.Tx) error {
				a, e := getAgent(tx, po)
				if e != nil {
					return e
				}
				return s.queuePOWorkItem(tx, j, a, action)
			})
			if (err == nil) != tc.ok {
				t.Fatalf("error=%v", err)
			}
			if !tc.ok {
				return
			}
			var next string
			if err := s.db.QueryRow(`SELECT job_id FROM workspace_reuse_leases WHERE source_job_id=?`, source).Scan(&next); err != nil {
				t.Fatal(err)
			}
			if reused, err := s.validateWorkspaceReuse(next, path); !reused || err != nil {
				t.Fatalf("lease=%v %v", reused, err)
			}
			stateDir := s.dir
			s.Close()
			reopened, err := Open(Options{Directory: stateDir})
			if err != nil {
				t.Fatal(err)
			}
			if reused, err := reopened.validateWorkspaceReuse(next, path); !reused || err != nil {
				t.Fatalf("reopened lease=%v %v", reused, err)
			}
			s = reopened
			defer s.Close()
			claimed, e := s.claim(nil)
			if e != nil || claimed == nil || claimed.ID != next || claimed.Request.Workspace != path {
				t.Fatalf("claimed retained workspace incorrectly: %v", e)
			}
			if reused, e := s.prepareWorkWorkspace("alpha", next, path); !reused || e != nil {
				t.Fatalf("prepare retained workspace: %v", e)
			}
			for _, part := range []string{"App-managed workspace reservation", source, next, worker, `"Worker"`, "display name is informational", "mount state or free space", "No legacy agent-chat-client"} {
				if !strings.Contains(claimed.Request.Instructions, part) {
					t.Fatalf("missing reservation proof %q", part)
				}
			}
			jq, e := exec.LookPath("jq")
			if e != nil {
				t.Fatal(e)
			}
			tmp := t.TempDir()
			script := filepath.Join(tmp, "fake-codex")
			capture := filepath.Join(tmp, "prompt.txt")
			fake := `#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; output="$1"; fi; shift; done
cat > "$PROMPT_CAPTURE"
printf '%s' '{"text":"ok","actions":[],"attachments":[]}' > "$output"
`
			if e = os.WriteFile(script, []byte(fake), 0700); e != nil {
				t.Fatal(e)
			}
			t.Setenv("PROMPT_CAPTURE", capture)
			runner, e := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(tmp, "native"), CodexPath: script, JQPath: jq})
			if e != nil {
				t.Fatal(e)
			}
			if _, e = runner.Execute(context.Background(), claimed.Request); e != nil {
				t.Fatalf("native fake run: %v", e)
			}
			prompt, e := os.ReadFile(capture)
			if e != nil {
				t.Fatal(e)
			}
			if !strings.Contains(string(prompt), "App-managed workspace reservation") || !strings.Contains(string(prompt), worker) {
				t.Fatal("native prompt omitted reservation proof")
			}
			otherAction := action
			otherAction.Title = "Competing phase"
			if err := s.write(func(tx *sql.Tx) error {
				a, e := getAgent(tx, po)
				if e != nil {
					return e
				}
				return s.queuePOWorkItem(tx, j, a, otherAction)
			}); err == nil {
				t.Fatal("competing lease accepted")
			}
			if err := os.WriteFile(filepath.Join(path, "receipt.txt"), []byte("receipt"), 0600); err != nil {
				t.Fatal(err)
			}
			var identity string
			if err := s.db.QueryRow(`SELECT identity FROM workspace_reuse_leases WHERE job_id=?`, next).Scan(&identity); err != nil {
				t.Fatal(err)
			}
			if _, err := readAttachmentsWithIdentity(path, []runtimeapi.Attachment{{Path: filepath.Join(path, "receipt.txt"), Name: "receipt.txt", MediaType: "text/plain"}}, identity); err != nil {
				t.Fatal(err)
			}
			if _, err := readAttachmentsWithIdentity(path, []runtimeapi.Attachment{{Path: filepath.Join(root, "outside.txt"), Name: "outside.txt", MediaType: "text/plain"}}, identity); err == nil {
				t.Fatal("outside attachment accepted")
			}
			if err := os.Rename(path, path+"-retained"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := s.validateWorkspaceReuse(next, path); err == nil {
				t.Fatal("directory replacement accepted")
			}
			if _, err := readAttachmentsWithIdentity(path, []runtimeapi.Attachment{{Path: filepath.Join(path, "receipt.txt"), Name: "receipt.txt", MediaType: "text/plain"}}, identity); err == nil {
				t.Fatal("replacement attachment root accepted")
			}
		})
	}
}

func TestFreshWorkspaceHasNoReservationProof(t *testing.T) {
	s, parent, _, worker := parentReportFixture(t)
	defer s.Close()
	if _, err := s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, parent); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, root); err != nil {
		t.Fatal(err)
	}
	var po string
	if err = s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); err != nil {
		t.Fatal(err)
	}
	err = s.write(func(tx *sql.Tx) error {
		a, e := getAgent(tx, po)
		if e != nil {
			return e
		}
		return s.queuePOWorkItem(tx, job{Project: "alpha", Task: parent, Kind: "po_followup"}, a, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Fresh", Body: "Work"})
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %v", err)
	}
	if strings.Contains(j.Request.Instructions, "App-managed workspace reservation") {
		t.Fatal("fresh work acquired reuse proof")
	}
}
