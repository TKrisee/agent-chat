//go:build darwin || linux

package service

import (
	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type completedReceiptRunner struct {
	result           runtimeapi.Result
	state            runtimeapi.State
	execute, recover int
}

func (r *completedReceiptRunner) Execute(context.Context, runtimeapi.Request) (runtimeapi.Result, error) {
	r.execute++
	return runtimeapi.Result{}, nil
}
func (r *completedReceiptRunner) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	r.recover++
	return r.result, r.state, nil
}

func TestWorkspaceReuse(t *testing.T) {
	for _, tc := range []struct {
		name, fence string
		ok          bool
	}{{"same owner", "", true}, {"pending future work", "future", true}, {"chained reuse", "chain", true}, {"receipt correction", "correction", true}, {"approval after launch", "laterapproval", true}, {"recover receipt", "recover", true}, {"recover with later pending", "recoverfuture", true}, {"recover with running competitor", "recoverrunning", true}, {"no completed journal", "recoverunknown", true}, {"unsafe saved action", "recoveraction", true}, {"replacement directory", "recoveridentity", true}, {"foreign worker", "worker", false}, {"stopped", "stop", false}, {"source uncertain", "uncertain", false}, {"active hold", "hold", false}, {"competing work", "busy", false}, {"multiple attempts", "multi", false}} {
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
			if tc.fence == "correction" {
				if err := s.write(func(tx *sql.Tx) error {
					var review, receipt, input string
					if e := tx.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='review'`, child).Scan(&review, &receipt); e != nil {
						return e
					}
					if e := tx.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, source).Scan(&input); e != nil {
						return e
					}
					if _, e := tx.Exec(`UPDATE jobs SET diagnostic='invalid runtime result' WHERE id=?`, review); e != nil {
						return e
					}
					correction := newID()
					if e := addMessage(tx, correction, po, po, "po", "receipt correction", "alpha", child); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,review_id) VALUES(?,?,1,'review',?,?)`, correction, review, input, receipt); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_child_receipt_corrections(source_id,task_id,review_job_id,parent_task_id) VALUES(?,?,?,?)`, correction, child, review, parent); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,?,?,?,'po_followup','completed',?,?,0)`, newID(), po, "alpha", child, correction, []byte("{}"), []byte("{}"))
					return e
				}); err != nil {
					t.Fatal(err)
				}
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
			if e := s.persistPreparedWorkRequest(claimed, false); e != nil {
				t.Fatal(e)
			}
			if strings.Contains(claimed.Request.Instructions, "App-managed fresh workspace allocation") {
				t.Fatal("reused workspace acquired fresh allocation notice")
			}
			if tc.fence == "future" {
				future, futureSource := newID(), newID()
				if e := s.write(func(tx *sql.Tx) error {
					if e := addMessage(tx, futureSource, po, worker, "po", "later work", "alpha", claimed.Task); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,task_id,?,'work','pending',request,0 FROM jobs WHERE id=?`, future, futureSource, next)
					return e
				}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.validateWorkspaceReuse(next, path); e == nil {
					t.Fatal("pending work did not fence launch")
				}
				if _, e := s.db.Exec(`UPDATE jobs SET status='running' WHERE id=?`, future); e != nil {
					t.Fatal(e)
				}
				if _, e := s.validateWorkspaceReuseMode(next, path, true); e == nil {
					t.Fatal("running competitor did not fence receipt")
				}
				if _, e := s.db.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, future); e != nil {
					t.Fatal(e)
				}
				if e := s.finish(*claimed, runtimeapi.Result{Text: "Completed evidence"}); e != nil {
					t.Fatal(e)
				}
				var state string
				var receipts int
				if e := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, next).Scan(&state); e != nil {
					t.Fatal(e)
				}
				if e := s.db.QueryRow(`SELECT count(*) FROM messages WHERE task_id=? AND sender=? AND recipient=? AND role='worker'`, claimed.Task, worker, po).Scan(&receipts); e != nil {
					t.Fatal(e)
				}
				if state != "completed" || receipts != 1 {
					t.Fatalf("state=%s receipts=%d", state, receipts)
				}
				return
			}
			if tc.fence == "chain" {
				if e := s.finish(*claimed, runtimeapi.Result{Text: "completed"}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.Exec(`UPDATE tasks SET status='completed' WHERE id=?`, claimed.Task); e != nil {
					t.Fatal(e)
				}
				var receipt string
				if e := s.db.QueryRow(`SELECT id FROM messages WHERE task_id=? AND sender=? AND recipient=? AND role='worker'`, claimed.Task, worker, po).Scan(&receipt); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.Exec(`UPDATE jobs SET status='completed',result=? WHERE agent_id=? AND task_id=? AND source_id=? AND kind='review'`, []byte("{}"), po, claimed.Task, receipt); e != nil {
					t.Fatal(e)
				}
				action.ReuseWorkspaceJob = next
				action.Title = "Third phase"
				if e := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, po)
					if e != nil {
						return e
					}
					return s.queuePOWorkItem(tx, j, a, action)
				}); e != nil {
					t.Fatalf("chain reservation: %v", e)
				}
				var third string
				if e := s.db.QueryRow(`SELECT job_id FROM workspace_reuse_leases WHERE source_job_id=?`, next).Scan(&third); e != nil {
					t.Fatal(e)
				}
				if _, e := s.validateWorkspaceReuse(third, path); e != nil {
					t.Fatalf("chain validation: %v", e)
				}
				if reused, e := s.prepareWorkWorkspace("alpha", third, path); !reused || e != nil {
					t.Fatalf("chain prepare: %v", e)
				}
				if _, e := s.db.Exec(`UPDATE workspace_reuse_leases SET identity='changed' WHERE job_id=?`, next); e != nil {
					t.Fatal(e)
				}
				if _, e := s.validateWorkspaceReuse(third, path); e == nil {
					t.Fatal("changed ancestor identity accepted")
				}
				return
			}
			if tc.fence == "laterapproval" {
				if _, e := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'decision','body','pending')`, newID(), parent, po); e != nil {
					t.Fatal(e)
				}
				if _, e := s.validateWorkspaceReuse(next, path); e == nil {
					t.Fatal("pending parent approval allowed a new launch")
				}
				if e := s.finish(*claimed, runtimeapi.Result{Text: "Evidence", Actions: []runtimeapi.Action{{Type: "post_group", Project: "alpha", Body: "Do not publish"}}}); e != nil {
					t.Fatal(e)
				}
				var state string
				var receipts, posts int
				_ = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, next).Scan(&state)
				_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE task_id=? AND sender=? AND recipient=? AND role='worker'`, claimed.Task, worker, po).Scan(&receipts)
				_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE text='Do not publish'`).Scan(&posts)
				if state != "completed" || receipts != 1 || posts != 0 {
					t.Fatalf("state=%s receipts=%d posts=%d", state, receipts, posts)
				}
				return
			}
			if strings.HasPrefix(tc.fence, "recover") {
				if _, e := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'decision','body','pending')`, newID(), parent, po); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.Exec(`UPDATE jobs SET status='uncertain',diagnostic=?,result=NULL WHERE id=?`, retainedReceiptDiagnostic, next); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, claimed.Task); e != nil {
					t.Fatal(e)
				}
				future := ""
				if tc.fence == "recoverfuture" || tc.fence == "recoverrunning" {
					future = newID()
					futureTask := newID()
					futureSource := newID()
					if _, e := s.db.Exec(`INSERT INTO tasks VALUES(?,'alpha','future','queued',?)`, futureTask, worker); e != nil {
						t.Fatal(e)
					}
					if e := s.write(func(tx *sql.Tx) error {
						return addMessage(tx, futureSource, po, worker, "po", "future", "alpha", futureTask)
					}); e != nil {
						t.Fatal(e)
					}
					status := "pending"
					if tc.fence == "recoverrunning" {
						status = "running"
					}
					if _, e := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,?,?,'work',?,request,0 FROM jobs WHERE id=?`, future, futureTask, futureSource, status, next); e != nil {
						t.Fatal(e)
					}
				}
				p := filepath.Join(path, "preflight.txt")
				if e := os.WriteFile(p, []byte("verified evidence"), 0600); e != nil {
					t.Fatal(e)
				}
				runner := &completedReceiptRunner{state: runtimeapi.Completed, result: runtimeapi.Result{Text: "Verified preflight", Actions: []runtimeapi.Action{{Type: "post_group", Project: "alpha", Body: "must not post"}}, Attachments: []runtimeapi.Attachment{{Path: p, Name: "preflight.txt", MediaType: "text/plain"}}}}
				if tc.fence == "recoverunknown" {
					runner.state = runtimeapi.Unknown
				}
				if tc.fence == "recoveraction" {
					runner.result.Actions = []runtimeapi.Action{{Type: "send_operator_previews"}}
				}
				if tc.fence == "recoveridentity" {
					if e := os.Rename(path, path+"-old"); e != nil {
						t.Fatal(e)
					}
					if e := os.Mkdir(path, 0700); e != nil {
						t.Fatal(e)
					}
				}
				id := newID()
				form := url.Values{"id": {id}, "job": {next}}
				request := func() int {
					r := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					r.SetPathValue("id", claimed.Task)
					w := httptest.NewRecorder()
					s.recoverRetainedReceiptWithRunner(w, r, runner)
					return w.Code
				}
				if tc.fence != "recover" && tc.fence != "recoverfuture" {
					if got := request(); got != 409 {
						t.Fatalf("unsafe recovery=%d", got)
					}
					var state string
					_ = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, next).Scan(&state)
					if state != "uncertain" || runner.execute != 0 {
						t.Fatalf("state=%s execute=%d", state, runner.execute)
					}
					return
				}
				if got := request(); got != 202 {
					t.Fatalf("recovery=%d", got)
				}
				if got := request(); got != 202 {
					t.Fatalf("retry=%d", got)
				}
				bad := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
				bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				bad.SetPathValue("id", newID())
				badResponse := httptest.NewRecorder()
				s.recoverRetainedReceiptWithRunner(badResponse, bad, runner)
				if badResponse.Code != 409 {
					t.Fatalf("wrong-task retry=%d", badResponse.Code)
				}
				if runner.execute != 0 || runner.recover != 1 {
					t.Fatalf("execute=%d recover=%d", runner.execute, runner.recover)
				}
				if future != "" {
					var status string
					if e := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, future).Scan(&status); e != nil || status != "pending" {
						t.Fatalf("future work changed: %s %v", status, e)
					}
				}
				var state, oldDiag string
				var posts, holds, receipts, approvals int
				_ = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, next).Scan(&state)
				_ = s.db.QueryRow(`SELECT prior_diagnostic FROM workspace_receipt_recoveries WHERE job_id=?`, next).Scan(&oldDiag)
				_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE text='must not post'`).Scan(&posts)
				_ = s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, parent).Scan(&holds)
				_ = s.db.QueryRow(`SELECT count(*) FROM workspace_receipt_recoveries r JOIN message_attachments a ON a.message_id=r.receipt_id WHERE r.job_id=?`, next).Scan(&receipts)
				_ = s.db.QueryRow(`SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, parent).Scan(&approvals)
				if state != "completed" || oldDiag != retainedReceiptDiagnostic || posts != 0 || holds != 0 || receipts != 1 || approvals != 1 {
					t.Fatalf("state=%s diagnostic=%q posts=%d holds=%d receipts=%d approvals=%d", state, oldDiag, posts, holds, receipts, approvals)
				}
				if tc.fence == "recoverfuture" {
					return
				}
				other := action
				other.Title = "No work before review"
				if err := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, po)
					if e != nil {
						return e
					}
					return s.queuePOWorkItem(tx, j, a, other)
				}); err == nil {
					t.Fatal("worker reused before recovered receipt review")
				}
				review, e := s.claim(nil)
				if e != nil || review == nil || review.Kind != "review" {
					t.Fatalf("review claim: %v", e)
				}
				if e = s.complete(*review, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: worker}, {Type: "report", Project: "alpha", Recipient: worker, Body: "Reviewed"}}}, nil, nil, nil); e != nil {
					t.Fatal(e)
				}
				var childStatus string
				_ = s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, claimed.Task).Scan(&childStatus)
				if childStatus != "completed" {
					var diag string
					_ = s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, review.ID).Scan(&diag)
					t.Fatalf("reviewed child status=%s diagnostic=%s", childStatus, diag)
				}
				var stillPending int
				_ = s.db.QueryRow(`SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, parent).Scan(&stillPending)
				if stillPending != 1 {
					t.Fatal("parent approval changed")
				}
				other.Title = "After review"
				if err := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, po)
					if e != nil {
						return e
					}
					return s.queuePOWorkItem(tx, j, a, other)
				}); err == nil {
					t.Fatal("pending parent approval did not block next phase")
				}
				if _, e := s.db.Exec(`UPDATE approvals SET status='approved' WHERE task_id=? AND status='pending'`, parent); e != nil {
					t.Fatal(e)
				}
				// Simulate normal completion of any parent notification turn before
				// requesting the distinct subsequent phase.
				if _, e := s.db.Exec(`UPDATE jobs SET status='completed' WHERE task_id=? AND kind='po_followup' AND status='pending'`, parent); e != nil {
					t.Fatal(e)
				}
				unrelatedTask, unrelatedSource, unrelatedJob := newID(), newID(), newID()
				if _, e := s.db.Exec(`INSERT INTO tasks VALUES(?,'alpha','Other','blocked',?)`, unrelatedTask, worker); e != nil {
					t.Fatal(e)
				}
				if e := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, unrelatedSource, po, worker, "po", "Other", "alpha", unrelatedTask)
				}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, unrelatedJob, worker, unrelatedTask, unrelatedSource, []byte("{}")); e != nil {
					t.Fatal(e)
				}
				if err := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, po)
					if e != nil {
						return e
					}
					return s.queuePOWorkItem(tx, j, a, other)
				}); err == nil {
					t.Fatal("unrelated worker uncertainty was bypassed")
				}
				if _, e := s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, unrelatedJob); e != nil {
					t.Fatal(e)
				}
				if err := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, po)
					if e != nil {
						return e
					}
					return s.queuePOWorkItem(tx, j, a, other)
				}); err != nil {
					t.Fatalf("reviewed, authorized subsequent phase: %v", err)
				}
				return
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
			identifiers := `Reservation identifiers: project "alpha", current task ` + claimed.Task + `, parent task ` + parent + `.`
			if !strings.Contains(string(prompt), identifiers) {
				t.Fatalf("native prompt omitted exact reservation identifiers: %q", identifiers)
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
