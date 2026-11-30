package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogSnapshotPlansAndRunsIndependentWorkers(t *testing.T) {
	f := newFastHandoffE2E(t)
	second := newID()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Second','worker','alpha','model','medium')`, second); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, rootPath); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO concurrency_settings(id,capacity) VALUES(1,9) ON CONFLICT(id) DO UPDATE SET capacity=9`); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	starts := make(chan string, 32)
	releaseFirst := make(chan struct{})
	releaseReview := make(chan struct{})
	reviewStarted := make(chan struct{}, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "po_backlog_plan":
			if req.BacklogPlan == nil || len(req.BacklogPlan.Issues) != 15 {
				return runtimeapi.Result{}, fmt.Errorf("snapshot not fully presented")
			}
			var acts []runtimeapi.Action
			for i, issue := range req.BacklogPlan.Issues {
				a := runtimeapi.Action{Type: "plan_backlog_issue", BacklogIssueID: issue.ID, BacklogIssueRevision: issue.Revision, BacklogDisposition: "ready", Recipient: f.worker, Title: "Task", Body: "Perform scoped fixture work."}
				if i == 1 {
					a.Recipient = second
				}
				if i == 14 {
					a.BacklogDisposition = "blocked"
					a.Recipient = ""
					a.Title = ""
					a.Body = "Needs an external input."
				}
				acts = append(acts, a)
			}
			return runtimeapi.Result{Actions: acts}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			starts <- req.AgentID
			if req.AgentID == f.worker {
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			}
			return runtimeapi.Result{Text: "Completed fixture."}, nil
		case "review":
			select {
			case reviewStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseReview:
			case <-ctx.Done():
				return runtimeapi.Result{}, ctx.Err()
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: req.Context[0].Sender}, {Type: "report", Body: "Reviewed."}}}, nil
		default:
			return runtimeapi.Result{Text: "No additional action."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	defer close(releaseReview)
	form := url.Values{"id": {newID()}, "source_project": {"fixture-project"}, "pagination_complete": {"true"}}
	for i := 0; i < 15; i++ {
		form.Add("issue_id", fmt.Sprintf("INL-%d", 1000+i))
		form.Add("revision", "r1")
		form.Add("title", fmt.Sprintf("Issue %d", i))
		form.Add("status", "open")
		form.Add("state_type", "unstarted")
		form.Add("description", "Scoped fixture.")
	}
	req := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("snapshot: %d %s", rec.Code, rec.Body.String())
	}
	first, other := "", ""
	select {
	case first = <-starts:
	case <-time.After(10 * time.Second):
		t.Fatal("first worker did not start")
	}
	select {
	case other = <-starts:
	case <-time.After(10 * time.Second):
		t.Fatal("second worker did not start")
	}
	if first == other {
		t.Fatal("same worker ran concurrently")
	}
	close(releaseFirst)
	select {
	case <-reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review did not start")
	}
	select {
	case <-starts:
	case <-time.After(10 * time.Second):
		t.Fatal("next worker did not start during review")
	}
	var planned, children, blocked int
	if err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition<>''),(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND child_id IS NOT NULL),(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition='blocked')`, form.Get("id"), form.Get("id"), form.Get("id")).Scan(&planned, &children, &blocked); err != nil || planned != 15 || children != 14 || blocked != 1 {
		t.Fatalf("planned=%d children=%d blocked=%d err=%v", planned, children, blocked, err)
	}
}

func TestActiveBacklogPlanFencesFreshRootFallback(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	source := addFastHandoffAssignment(t, f, "Held source", "assigned")
	var sourceJob, sourceMessage string
	if err := f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&sourceJob, &sourceMessage); err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		if e := recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.task); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, sourceJob); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO backlog_snapshots(id,project_id,parent_id,po_id,grant_origin,goal_revision,assignment_id,source_project) VALUES(?,'alpha',?,?,?,?,?,'fixture')`, f.priorOrigin, f.task, f.po, f.priorOrigin, f.revision, f.priorAssignment)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.complete(job{ID: sourceJob, Agent: f.po, Project: "alpha", Task: source, Source: sourceMessage, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	var outcome, reason string
	if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'),outcome,COALESCE(root_disposition,'') FROM independent_parent_wakes WHERE source_job_id=?`, sourceJob).Scan(&count, &outcome, &reason); err != nil || count != 0 || outcome != "unavailable" || !strings.Contains(reason, "backlog plan") {
		t.Fatalf("count=%d outcome=%q reason=%q err=%v", count, outcome, reason, err)
	}
}
