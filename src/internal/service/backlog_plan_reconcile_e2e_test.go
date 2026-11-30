package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

type backlogReconcileTestRunner struct{ runnerFuncs }

func (backlogReconcileTestRunner) Diagnostic(runtimeapi.Request) (string, error) {
	return rejectedBacklogPlanDiagnostic, nil
}

func TestBacklogReconciliationReplacesOnlyTheExactRejectedPlan(t *testing.T) {
	f := newFastHandoffE2E(t)
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, operation := newID(), newID()
	planning := make(chan runtimeapi.Request, 2)
	workerStarted := make(chan runtimeapi.Request, 1)
	finishWorker := make(chan struct{})
	var attempts atomic.Int32
	runner := backlogReconcileTestRunner{fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case runtimeapi.BacklogPlanKind:
			if req.BacklogPlan == nil || len(req.BacklogPlan.Issues) != 1 {
				return runtimeapi.Result{}, errors.New("fixture lost the pinned issue")
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			planning <- req
			issue := req.BacklogPlan.Issues[0]
			plan := runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: runtimeapi.BacklogPlanIssueAction, Project: "alpha",
				BacklogIssueID: issue.ID, BacklogIssueRevision: issue.Revision, BacklogDisposition: "ready",
				Title: "Verify the fixture", Body: "Verify the fixture once.", Recipient: f.worker,
			}}}
			if attempts.Add(1) == 1 {
				plan.Actions[0].Recipient = "syntactically-valid-but-unpinned-worker"
				// The native adapter rejects the entire result. Returning a plan plus an
				// error also proves the service takes no action on rejected output.
				return plan, errors.New(rejectedBacklogPlanDiagnostic)
			}
			return plan, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			workerStarted <- req
			select {
			case <-finishWorker:
				return runtimeapi.Result{Text: "Verified the fixture."}, nil
			case <-ctx.Done():
				return runtimeapi.Result{}, ctx.Err()
			}
		default:
			return runtimeapi.Result{Text: "No further fixture action."}, nil
		}
	})}
	stop := runTest(t, f.s, runner)
	defer stop()
	defer close(finishWorker)

	post := func(endpoint string, form url.Values, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s: got %d, want %d: %s", endpoint, response.Code, want, response.Body.String())
		}
	}
	receive := func(ch <-chan runtimeapi.Request, name string) runtimeapi.Request {
		t.Helper()
		select {
		case req := <-ch:
			return req
		case <-time.After(8 * time.Second):
			t.Fatalf("missing %s", name)
			return runtimeapi.Request{}
		}
	}
	const endpoint = "/api/projects/alpha/backlog-snapshot"
	post(endpoint, url.Values{
		"id": {snapshot}, "source_project": {"fixture-project"}, "pagination_complete": {"true"},
		"issue_id": {"INL-9001"}, "revision": {"exact-r1"}, "title": {"Fixture"}, "status": {"Backlog"},
		"state_type": {"backlog"}, "description": {"Exact authorized scope."},
	}, http.StatusAccepted)
	old := receive(planning, "initial planner")
	var uncertain bool
	for until := time.Now().Add(8 * time.Second); time.Now().Before(until); time.Sleep(15 * time.Millisecond) {
		if err := f.s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? AND status='uncertain' AND diagnostic=? AND result IS NULL)`,
			old.ID, rejectedBacklogPlanDiagnostic).Scan(&uncertain); err != nil {
			t.Fatal(err)
		}
		if uncertain {
			break
		}
	}
	if !uncertain {
		t.Fatal("initial rejected plan was not durably classified")
	}
	var dispositions, children int
	if err := f.s.db.QueryRow(`SELECT count(NULLIF(disposition,'')),count(child_id) FROM backlog_snapshot_issues WHERE snapshot_id=?`, snapshot).
		Scan(&dispositions, &children); err != nil || dispositions != 0 || children != 0 {
		t.Fatalf("pre-apply failure changed the plan: dispositions=%d children=%d err=%v", dispositions, children, err)
	}
	form := url.Values{
		"id": {operation}, "snapshot": {snapshot}, "job": {old.ID},
		"acknowledge_prior_uncertainty": {"false"}, "evidence": {"The app applied no plan. External tool history is unavailable."},
	}
	post(endpoint+"/reconcile", form, http.StatusBadRequest)
	form.Set("acknowledge_prior_uncertainty", "true")
	if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
		t.Fatal(err)
	}
	post(endpoint+"/reconcile", form, http.StatusConflict)
	if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, f.revision); err != nil {
		t.Fatal(err)
	}
	form.Set("job", newID())
	post(endpoint+"/reconcile", form, http.StatusConflict)
	form.Set("job", old.ID)
	post(endpoint+"/reconcile", form, http.StatusAccepted)
	post(endpoint+"/reconcile", form, http.StatusAccepted)
	form.Set("id", newID())
	post(endpoint+"/reconcile", form, http.StatusConflict)

	fresh := receive(planning, "replacement planner")
	if old.ID == fresh.ID || fresh.AgentID != f.po || fresh.TaskID != "" ||
		fresh.BacklogPlan.SnapshotID != snapshot || fresh.BacklogPlan.ParentTaskID != old.BacklogPlan.ParentTaskID ||
		fresh.BacklogPlan.Cursor != 0 || fresh.BacklogPlan.Issues[0] != old.BacklogPlan.Issues[0] {
		t.Fatal("replacement did not keep the exact current snapshot under a distinct attempt")
	}
	started := receive(workerStarted, "actual worker start")
	var preserved, actor, origin, replacement string
	var reconciliations, workJobs, starts int
	err := f.s.db.QueryRow(`SELECT old.status, m.sender,m.role,r.replacement_job_id,
		(SELECT count(*) FROM backlog_plan_reconciliations WHERE snapshot_id=r.snapshot_id),
		(SELECT count(*) FROM jobs w JOIN backlog_snapshot_issues i ON i.child_id=w.task_id WHERE i.snapshot_id=r.snapshot_id AND w.kind='work'),
		(SELECT count(*) FROM workflow_notices WHERE event_key='start:'||?)
		FROM backlog_plan_reconciliations r JOIN jobs old ON old.id=r.prior_job_id JOIN messages m ON m.id=r.request_id
		WHERE r.request_id=? AND r.prior_job_id=? AND old.result IS NULL AND old.diagnostic=?`,
		started.ID, operation, old.ID, rejectedBacklogPlanDiagnostic).
		Scan(&preserved, &actor, &origin, &replacement, &reconciliations, &workJobs, &starts)
	if err != nil || preserved != "uncertain" || actor != operator || origin != "operator" || replacement != fresh.ID ||
		reconciliations != 1 || workJobs != 1 || starts != 1 || attempts.Load() != 2 || started.AgentID != f.worker {
		t.Fatalf("old=%s actor=%s/%s replacement=%s reconciliations=%d jobs=%d starts=%d attempts=%d err=%v",
			preserved, actor, origin, replacement, reconciliations, workJobs, starts, attempts.Load(), err)
	}
}
