package service

import (
	"context"
	"database/sql"
	"errors"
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

func TestBacklogReviewRecoversLocalHoldAndWakesExactParent(t *testing.T) {
	f := newFastHandoffE2E(t)
	other := newID()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Independent','worker','alpha','model','medium')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, workspace); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}

	const progress = "The first fixture needs one input; the independent fixture continues."
	const groupText = "The first fixture is held for its missing input."
	heldReview := runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "hold_task", Project: "alpha", Body: "The first fixture lacks its exact source input."},
		{Type: "report_progress", Project: "alpha", Recipient: root, Body: progress},
		{Type: "post_group", Project: "alpha", Body: groupText},
	}}
	snapshot := newID()
	starts := make(chan runtimeapi.Request, 2)
	wakes := make(chan runtimeapi.Request, 1)
	savedReview := make(chan runtimeapi.Request, 1)
	finishFirst := make(chan struct{})
	finishSibling := make(chan struct{})
	var reviewExecutions, reviewRecoveries atomic.Int32
	runner := runnerFuncs{
		execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			switch req.Kind {
			case runtimeapi.BacklogPlanKind:
				items := req.BacklogPlan.Issues
				return runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: runtimeapi.BacklogPlanIssueAction, Project: "alpha", BacklogIssueID: items[0].ID, BacklogIssueRevision: items[0].Revision, BacklogDisposition: "ready", Recipient: f.worker, Title: "First fixture", Body: "Check the first fixture."},
					{Type: runtimeapi.BacklogPlanIssueAction, Project: "alpha", BacklogIssueID: items[1].ID, BacklogIssueRevision: items[1].Revision, BacklogDisposition: "ready", Recipient: other, Title: "Independent fixture", Body: "Check the independent fixture."},
				}}, nil
			case "work":
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				starts <- req
				wait := finishFirst
				if req.AgentID == other {
					wait = finishSibling
				}
				select {
				case <-wait:
					return runtimeapi.Result{Text: "The fixture result is available for review."}, nil
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			case "review":
				reviewExecutions.Add(1)
				savedReview <- req
				// Model the durable receipt being ready before the database commits.
				return runtimeapi.Result{}, errors.New("fixture saved result awaiting recovery")
			case "po_followup":
				wakes <- req
				return runtimeapi.Result{Text: "The independent fixture can continue."}, nil
			default:
				return runtimeapi.Result{Text: "No fixture action."}, nil
			}
		},
		recover: func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			if req.Kind == "review" {
				reviewRecoveries.Add(1)
				return heldReview, runtimeapi.Completed, nil
			}
			return runtimeapi.Result{}, runtimeapi.Unknown, nil
		},
	}
	stop := runTest(t, f.s, runner)
	defer stop()
	defer close(finishSibling)
	form := url.Values{
		"id": {snapshot}, "source_project": {"fixture-project"}, "pagination_complete": {"true"},
		"issue_id": {"INL-9101", "INL-9102"}, "revision": {"r1", "r2"}, "title": {"First", "Independent"},
		"status": {"Backlog", "Backlog"}, "state_type": {"backlog", "backlog"}, "description": {"First fixture.", "Independent fixture."},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("backlog snapshot: %d %s", rec.Code, rec.Body.String())
	}
	receive := func(ch <-chan runtimeapi.Request, reason string) runtimeapi.Request {
		t.Helper()
		select {
		case req := <-ch:
			return req
		case <-time.After(8 * time.Second):
			t.Fatalf("no %s", reason)
			return runtimeapi.Request{}
		}
	}
	first := receive(starts, "first worker start")
	sibling := receive(starts, "second worker start")
	if first.AgentID == other {
		first, sibling = sibling, first
	}
	if first.AgentID != f.worker || sibling.AgentID != other {
		t.Fatal("incorrect planned workers started")
	}
	close(finishFirst)
	review := receive(savedReview, "saved child review")
	wake := receive(wakes, "backlog parent follow-up")
	var parent, assignment, parentStatus, heldStatus, resultStatus, siblingStatus string
	var localHolds, rootProgress, groupPosts, deliveredWakes int
	err = f.s.db.QueryRow(`SELECT b.parent_id,b.assignment_id,p.status,c.status,r.status,other.status,
		(SELECT count(*) FROM task_holds h JOIN task_local_holds l ON l.job_id=h.job_id WHERE h.job_id=r.id AND h.task_id=c.id AND h.status='active'),
		(SELECT count(*) FROM messages WHERE task_id=c.id AND sender=b.po_id AND recipient='root' AND text=?),
		(SELECT count(*) FROM messages WHERE project_id=b.project_id AND sender=b.po_id AND recipient='group:alpha' AND text=?),
		(SELECT count(*) FROM po_parent_outcome_events e WHERE e.job_id=r.id AND e.parent_task_id=b.parent_id AND e.delivered_source_id IS NOT NULL)
		FROM backlog_snapshots b JOIN tasks p ON p.id=b.parent_id JOIN jobs r ON r.id=? JOIN tasks c ON c.id=r.task_id
		JOIN jobs other ON other.id=? WHERE b.id=?`, progress, groupText, review.ID, sibling.ID, snapshot).
		Scan(&parent, &assignment, &parentStatus, &heldStatus, &resultStatus, &siblingStatus, &localHolds, &rootProgress, &groupPosts, &deliveredWakes)
	if err != nil || review.TaskID != first.TaskID || wake.TaskID != parent || !hasFastHandoffInput(wake, assignment) ||
		parentStatus != "assigned" || heldStatus != "blocked" || resultStatus != "completed" || siblingStatus != "running" ||
		localHolds != 1 || rootProgress != 1 || groupPosts != 1 || deliveredWakes != 1 ||
		reviewExecutions.Load() != 1 || reviewRecoveries.Load() != 1 {
		t.Fatalf("backlog review: parent=%s child=%s review=%s sibling=%s holds=%d progress=%d posts=%d wakes=%d executions=%d recoveries=%d err=%v",
			parentStatus, heldStatus, resultStatus, siblingStatus, localHolds, rootProgress, groupPosts, deliveredWakes, reviewExecutions.Load(), reviewRecoveries.Load(), err)
	}
}
