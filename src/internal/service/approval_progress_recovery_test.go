package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestApprovedProgressRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, fence string
		want        int
	}{{"unrelated uncertainty", "sibling", 202}, {"changed target", "changedtarget", 202}, {"changed workspace", "changedworkspace", 202}, {"same worker uncertainty", "worker", 409}, {"same allocation uncertain", "lease", 409}, {"stop", "stop", 409}, {"bad source", "source", 409}, {"extra action", "extra", 409}} {
		t.Run(tc.name, func(t *testing.T) {
			s, parent, child, worker := parentReportFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			if _, e := s.db.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); e != nil {
				t.Fatal(e)
			}
			if _, e := s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, parent); e != nil {
				t.Fatal(e)
			}
			var po, source string
			if e := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); e != nil {
				t.Fatal(e)
			}
			if e := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='work'`, child).Scan(&source); e != nil {
				t.Fatal(e)
			}
			root, e := filepath.EvalSymlinks(t.TempDir())
			if e != nil {
				t.Fatal(e)
			}
			if e = os.Mkdir(filepath.Join(root, source), 0700); e != nil {
				t.Fatal(e)
			}
			if _, e = s.db.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, root); e != nil {
				t.Fatal(e)
			}
			if _, e = s.db.Exec(`INSERT INTO project_workspace_jobs(job_id,path,created) VALUES(?,?,1)`, source, filepath.Join(root, source)); e != nil {
				t.Fatal(e)
			}
			decision := newID()
			if e = s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Pilot','Approved scope','approved')`, newID(), parent, po); e != nil {
					return e
				}
				if e := addMessage(tx, decision, operator, po, "operator", "Operator approved “Pilot”.\nApproved scope", "alpha", parent); e != nil {
					return e
				}
				payload := fmt.Sprintf(`{"text":"","actions":[{"type":"queue_work_item","project":"alpha","title":"Pilot","body":"Scoped","recipient":%q,"depends_on":["prior"],"category":"implementation","reuse_workspace_job":%q},{"type":"report_progress","project":"alpha","title":"","body":"Planning","recipient":"root"}],"attachments":[]}`, worker, source)
				if tc.fence == "extra" {
					payload = `{"text":"","actions":[{"type":"stop_project","project":"alpha","title":"","body":"","recipient":""}],"attachments":[]}`
				}
				_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,diagnostic,next_at) VALUES(?,?,'alpha',?,?,'approval_approved','completed',?,?,?,0)`, newID(), po, parent, decision, []byte("{}"), []byte(payload), "invalid runtime result: progress note outside PO task scope")
				return e
			}); e != nil {
				t.Fatal(e)
			}
			if tc.fence == "stop" {
				_, _ = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
			}
			if tc.fence == "source" {
				_, _ = s.db.Exec(`UPDATE project_workspace_jobs SET created=0 WHERE job_id=?`, source)
			}
			if tc.fence == "sibling" || tc.fence == "worker" || tc.fence == "lease" {
				other := newID()
				otherSource := newID()
				who := worker
				if tc.fence == "sibling" || tc.fence == "lease" {
					who = newID()
					if _, e = s.db.Exec(`INSERT INTO agents VALUES(?,'Other','worker','alpha','model','medium')`, who); e != nil {
						t.Fatal(e)
					}
				}
				if _, e = s.db.Exec(`INSERT INTO tasks VALUES(?,'alpha','Other','blocked',?)`, other, who); e != nil {
					t.Fatal(e)
				}
				if _, e = s.db.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, other); e != nil {
					t.Fatal(e)
				}
				if e = s.write(func(tx *sql.Tx) error { return addMessage(tx, otherSource, po, who, "po", "Other", "alpha", other) }); e != nil {
					t.Fatal(e)
				}
				otherJob := newID()
				if _, e = s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, otherJob, who, other, otherSource, []byte("{}")); e != nil {
					t.Fatal(e)
				}
				if tc.fence == "lease" {
					if _, e = s.db.Exec(`INSERT INTO workspace_reuse_leases(job_id,source_job_id,path,identity) VALUES(?,?,?,'identity')`, otherJob, source, filepath.Join(root, source)); e != nil {
						t.Fatal(e)
					}
				}
			}
			id := newID()
			if got := postContinuationID(s, parent, "Continue within the approved scope.", id); got != tc.want {
				t.Fatalf("status=%d", got)
			}
			if tc.want != 202 {
				return
			}
			if got := postContinuationID(s, parent, "Continue within the approved scope.", id); got != 202 {
				t.Fatalf("retry=%d", got)
			}
			follow := followupClaim(t, s)
			recipient, workspace := worker, source
			if tc.fence == "changedtarget" {
				recipient = newID()
			}
			if tc.fence == "changedworkspace" {
				workspace = newID()
			}
			if e := s.complete(follow, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: recipient, Title: "Fresh phase", Body: "Scoped", ReuseWorkspaceJob: workspace}}}, nil, nil, nil); e != nil {
				t.Fatal(e)
			}
			var n int
			_ = s.db.QueryRow(`SELECT count(*) FROM workspace_reuse_leases WHERE source_job_id=?`, source).Scan(&n)
			if tc.fence == "changedtarget" || tc.fence == "changedworkspace" {
				if n != 0 {
					t.Fatal("changed target applied")
				}
				return
			}
			if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
				var diag string
				if err := s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, follow.ID).Scan(&diag); err != nil {
					t.Fatal(err)
				}
				if n != 0 || !strings.Contains(diag, "workspace reuse is unsupported on this platform") {
					t.Fatalf("unsupported platform: lease=%d diagnostic=%s", n, diag)
				}
				return
			}
			if n != 1 {
				var diag string
				_ = s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, follow.ID).Scan(&diag)
				t.Fatalf("lease=%d diagnostic=%s", n, diag)
			}
		})
	}
}

func TestApprovedCallbackCanQueueAndReportProgress(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			s, parent, po, worker := continuationFixture(t)
			defer s.Close()
			decision, id := newID(), newID()
			if e := s.write(func(tx *sql.Tx) error {
				status := "approved"
				if !valid {
					status = "denied"
				}
				if _, e := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Pilot','Approved scope',?)`, newID(), parent, po, status); e != nil {
					return e
				}
				if e := addMessage(tx, decision, operator, po, "operator", "Operator approved “Pilot”.\nApproved scope", "alpha", parent); e != nil {
					return e
				}
				_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'approval_approved','submitted',?,0)`, id, po, parent, decision, []byte("{}"))
				return e
			}); e != nil {
				t.Fatal(e)
			}
			j := job{ID: id, Agent: po, Project: "alpha", Task: parent, Source: decision, Kind: "approval_approved", Request: runtimeapi.Request{Role: "po"}}
			if e := s.complete(j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Work", Body: "Scoped"}, {Type: "report_progress", Project: "alpha", Recipient: root, Body: "Started"}}}, nil, nil, nil); e != nil {
				t.Fatal(e)
			}
			var n int
			_ = s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&n)
			if valid && n != 1 || !valid && n != 0 {
				t.Fatalf("valid=%v children=%d", valid, n)
			}
		})
	}
}
