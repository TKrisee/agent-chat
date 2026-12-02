package service

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogDistinctScopeNormalEntry(t *testing.T) {
	for _, mode := range []string{"accepted", "busy_other", "missing_task", "extra_task", "child_hold", "unknown", "same_brief", "stale_goal", "active_worker", "changed_plan"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			rootPath, e := filepath.EvalSymlinks(t.TempDir())
			if e != nil {
				t.Fatal(e)
			}
			oldChild, source, receipt, work, review, report := newID(), newID(), newID(), newID(), newID(), newID()
			if e = f.s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, rootPath); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
					return e
				}
				if e := recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','INL-9001 prior accepted','completed',?)`, oldChild, f.po); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, oldChild); e != nil {
					return e
				}
				brief := "Prior source trace."
				if mode == "same_brief" {
					brief = "Distinct fixture work."
				}
				if e := addMessage(tx, source, f.po, f.worker, "po", brief, "alpha", oldChild); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'work','completed','{}','{}',0)`, work, f.worker, oldChild, source); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, f.worker, f.po, "worker", "Prior receipt.", "alpha", oldChild); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'review','completed','{}','{}',0)`, review, f.po, oldChild, receipt); e != nil {
					return e
				}
				if e := addMessage(tx, report, f.po, f.po, "po", "Accepted prior review.", "alpha", oldChild); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, oldChild, report, review); e != nil {
					return e
				}
				var assignmentJob string
				if e := tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment).Scan(&assignmentJob); e != nil {
					return e
				}
				_, e := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, assignmentJob, f.task, f.po, f.priorAssignment, f.priorAssignment)
				return e
			}); e != nil {
				t.Fatal(e)
			}
			var starts atomic.Int32
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "po_backlog_plan":
					i := req.BacklogPlan.Issues[0]
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "plan_backlog_issue", BacklogIssueID: i.ID, BacklogIssueRevision: i.Revision, BacklogDisposition: "ready", Recipient: f.worker, Title: "New scope", Body: "Distinct fixture work."}}}, nil
				case "work":
					if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
						return runtimeapi.Result{}, e
					}
					runtimeapi.NotifyStart(ctx)
					starts.Add(1)
					return runtimeapi.Result{Text: "done"}, nil
				default:
					return runtimeapi.Result{Text: "done"}, nil
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			snapshot := newID()
			form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}, "issue_id": {"INL-9001"}, "revision": {"r1"}, "title": {"Fixture"}, "status": {"Backlog"}, "state_type": {"unstarted"}, "description": {"Scope"}}
			post := func(path string, form url.Values) int {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				w := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(w, r)
				return w.Code
			}
			if got := post("/api/projects/alpha/backlog-snapshot", form); got != 202 {
				t.Fatalf("snapshot=%d", got)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				var state string
				_ = f.s.db.QueryRow(`SELECT disposition FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9001'`, snapshot).Scan(&state)
				if state == "ready" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("plan not ready")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if starts.Load() != 0 {
				t.Fatal("prior overlap failed to fence")
			}
			if mode == "child_hold" {
				if _, e = f.s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'review',?,?,'active')`, review, oldChild, f.po, source, source); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "unknown" {
				if _, e = f.s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, work); e != nil {
					t.Fatal(e)
				}
			}
			var busyID string
			if mode == "busy_other" {
				busyID = newID()
				busyTask, busySource := newID(), newID()
				if e = f.s.write(func(tx *sql.Tx) error {
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Unrelated work','queued',?)`, busyTask, f.worker); e != nil {
						return e
					}
					if e := addMessage(tx, busySource, f.po, f.worker, "po", "Unrelated", "alpha", busyTask); e != nil {
						return e
					}
					// Keep the synthetic running job out of recovery until the test completes it.
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','running','{}',?)`, busyID, f.worker, busyTask, busySource, now()+time.Hour.Milliseconds())
					return e
				}); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "active_worker" {
				if _, e = f.s.db.Exec(`UPDATE jobs SET status='running' WHERE id=?`, work); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "changed_plan" {
				if _, e = f.s.db.Exec(`UPDATE jobs SET diagnostic='plan invalid' WHERE source_id IN (SELECT source_id FROM backlog_plan_turns WHERE snapshot_id=?)`, snapshot); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "stale_goal" {
				if _, e = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); e != nil {
					t.Fatal(e)
				}
			}
			request := newID()
			reconcile := url.Values{"id": {request}, "snapshot": {snapshot}, "issue": {"INL-9001"}, "evidence": {"Operator confirms the new scope differs from the prior receipt."}, "task_id": {oldChild}}
			if mode == "missing_task" {
				reconcile.Del("task_id")
			}
			if mode == "extra_task" {
				reconcile.Add("task_id", newID())
			}
			got := post("/api/projects/alpha/backlog-distinct-scope", reconcile)
			if mode != "accepted" && mode != "busy_other" {
				if got < 400 {
					t.Fatalf("%s accepted %d", mode, got)
				}
				if starts.Load() != 0 {
					t.Fatal("unexpected start")
				}
				return
			}
			if got != 202 {
				t.Fatalf("distinct=%d", got)
			}
			if got = post("/api/projects/alpha/backlog-distinct-scope", reconcile); got != 202 {
				t.Fatalf("retry=%d", got)
			}
			reconcile.Set("evidence", "Different statement.")
			if got = post("/api/projects/alpha/backlog-distinct-scope", reconcile); got != 409 {
				t.Fatalf("changed retry=%d", got)
			}
			reconcile.Set("id", newID())
			if got = post("/api/projects/alpha/backlog-distinct-scope", reconcile); got != 409 {
				t.Fatalf("duplicate scope=%d", got)
			}

			if mode == "busy_other" {
				var n int
				if e = f.s.db.QueryRow(`SELECT count(*) FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id WHERE i.snapshot_id=? AND j.kind='work' AND j.status='pending'`, snapshot).Scan(&n); e != nil || n != 1 {
					t.Fatalf("busy worker pending=%d err=%v", n, e)
				}
				if starts.Load() != 0 {
					t.Fatal("busy worker started concurrently")
				}
				if _, e = f.s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, busyID); e != nil {
					t.Fatal(e)
				}
				f.s.signal()
			}
			for starts.Load() == 0 {
				if time.Now().After(deadline) {
					t.Fatal("authorized distinct work did not start")
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(100 * time.Millisecond)
			if starts.Load() != 1 {
				t.Fatalf("starts=%d", starts.Load())
			}
		})
	}
}
