package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogSnapshotPlansPinsAcrossTwoTurns(t *testing.T) {
	f := newFastHandoffE2E(t)
	other := newID()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO agents VALUES(?,'Second issue worker','worker','alpha','model','medium')`, other); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}

	const count = 26
	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture-linear-project"}, "pagination_complete": {"true"}}
	var issues, revisions []string
	for index := 0; index < count; index++ {
		issues = append(issues, fmt.Sprintf("INL-%d", 3000+index))
		revisions = append(revisions, fmt.Sprintf("revision-%d", index))
		form.Add("issue_id", issues[index])
		form.Add("revision", revisions[index])
		form.Add("title", fmt.Sprintf("Fixture issue %d", index))
		form.Add("status", "Backlog")
		form.Add("state_type", "backlog")
		form.Add("description", "Scoped fixture input.")
	}
	readyWorkers := map[string]string{issues[0]: f.worker, issues[count-1]: other}
	plans := make(chan runtimeapi.Request, 2)
	starts := make(chan runtimeapi.Request, len(readyWorkers))
	allowSecondPlan := make(chan struct{})
	allowWorkerFinish := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case runtimeapi.BacklogPlanKind:
			if req.BacklogPlan == nil {
				return runtimeapi.Result{}, fmt.Errorf("missing pinned snapshot")
			}
			plans <- req
			if req.BacklogPlan.Cursor != 0 {
				select {
				case <-allowSecondPlan:
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			}
			var actions []runtimeapi.Action
			for _, issue := range req.BacklogPlan.Issues {
				action := runtimeapi.Action{
					Type: runtimeapi.BacklogPlanIssueAction, Project: req.ProjectID,
					BacklogIssueID: issue.ID, BacklogIssueRevision: issue.Revision,
					BacklogDisposition: "no_action", Body: "The fixture needs no work on this issue.",
				}
				if worker := readyWorkers[issue.ID]; worker != "" {
					action.BacklogDisposition = "ready"
					action.Recipient = worker
					action.Title = "Verify assigned fixture"
					action.Body = "Verify the scoped fixture for " + issue.ID + "."
				}
				actions = append(actions, action)
			}
			return runtimeapi.Result{Actions: actions}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			starts <- req
			select {
			case <-allowWorkerFinish:
				return runtimeapi.Result{Text: "Completed scoped fixture."}, nil
			case <-ctx.Done():
				return runtimeapi.Result{}, ctx.Err()
			}
		default:
			return runtimeapi.Result{Text: "No further fixture action."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	defer close(allowWorkerFinish)
	submit := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(response, req)
		if response.Code != http.StatusAccepted {
			t.Fatalf("snapshot intake: %d %s", response.Code, response.Body.String())
		}
	}
	receive := func(ch <-chan runtimeapi.Request, desc string) runtimeapi.Request {
		t.Helper()
		select {
		case req := <-ch:
			return req
		case <-time.After(10 * time.Second):
			t.Fatalf("did not observe %s", desc)
			return runtimeapi.Request{}
		}
	}
	submit()
	var parent string
	for _, chunk := range []struct{ first, end int }{{0, runtimeapi.MaxBacklogPlanChunk}, {runtimeapi.MaxBacklogPlanChunk, count}} {
		req := receive(plans, "PO backlog planning turn")
		plan := req.BacklogPlan
		if req.AgentID != f.po || req.ProjectID != "alpha" || req.TaskID != "" || plan.SnapshotID != snapshot ||
			plan.ParentTaskID == "" || plan.Cursor != chunk.first || len(plan.Issues) != chunk.end-chunk.first {
			t.Fatalf("unexpected pinned plan turn: po=%q project=%q task=%q snapshot=%q parent=%q cursor=%d issues=%d",
				req.AgentID, req.ProjectID, req.TaskID, plan.SnapshotID, plan.ParentTaskID, plan.Cursor, len(plan.Issues))
		}
		if parent == "" {
			parent = plan.ParentTaskID
		} else if parent != plan.ParentTaskID {
			t.Fatal("continuation left the snapshot's assignment")
		}
		for offset, issue := range plan.Issues {
			index := chunk.first + offset
			if issue.ID != issues[index] || issue.Revision != revisions[index] || issue.StateType != "backlog" {
				t.Fatalf("pin at ordinal %d changed: %#v", index, issue)
			}
		}
	}
	var planned, workJobs int
	if err = f.s.db.QueryRow(`SELECT
		(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition<>''),
		(SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=? AND j.kind='work')`,
		snapshot, parent).Scan(&planned, &workJobs); err != nil || planned != runtimeapi.MaxBacklogPlanChunk || workJobs != 0 {
		t.Fatalf("prior chunk persistence or premature admission: planned=%d worker jobs=%d err=%v", planned, workJobs, err)
	}
	submit()
	close(allowSecondPlan)
	started := make(map[string]runtimeapi.Request)
	for range readyWorkers {
		req := receive(starts, "worker start after complete planning")
		if _, duplicated := started[req.AgentID]; duplicated {
			t.Fatalf("same worker admitted twice: %s", req.AgentID)
		}
		started[req.AgentID] = req
	}
	var turns, cleanTurns, issueCount, notPlanned int
	if err = f.s.db.QueryRow(`SELECT count(*),COALESCE(sum(j.status='completed' AND COALESCE(j.diagnostic,'')=''),0),
		(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=?),
		(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition=''),
		(SELECT count(*) FROM jobs w JOIN po_work_items i ON i.child_task_id=w.task_id WHERE i.parent_task_id=? AND w.kind='work')
		FROM backlog_plan_turns p JOIN jobs j ON j.source_id=p.source_id WHERE p.snapshot_id=?`, snapshot, snapshot, parent, snapshot).
		Scan(&turns, &cleanTurns, &issueCount, &notPlanned, &workJobs); err != nil ||
		turns != 2 || cleanTurns != 2 || issueCount != count || notPlanned != 0 || workJobs != len(readyWorkers) {
		t.Fatalf("turns=%d clean=%d issues=%d unresolved=%d worker jobs=%d err=%v", turns, cleanTurns, issueCount, notPlanned, workJobs, err)
	}
	for issue, worker := range readyWorkers {
		var child, owner string
		var starts int
		req := started[worker]
		if err = f.s.db.QueryRow(`SELECT i.child_id,i.worker_id,(SELECT count(*) FROM workflow_notices WHERE event_key='start:'||?)
			FROM backlog_snapshot_issues i WHERE i.snapshot_id=? AND i.issue_id=? AND i.disposition='ready'`,
			req.ID, snapshot, issue).Scan(&child, &owner, &starts); err != nil || child != req.TaskID || owner != worker || starts != 1 {
			t.Fatalf("%s admission: child=%q owner=%q start receipts=%d err=%v", issue, child, owner, starts, err)
		}
	}
}
