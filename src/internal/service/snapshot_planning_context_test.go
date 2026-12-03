package service

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryPOClaimIncludesAuthorizedSavedSnapshot(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-2073", "INL-2075", "INL-2102"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue + " scoped title", "status": "Open", "state_type": "unstarted", "description": "Fixture scope."} {
			form.Add(k, v)
		}
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f.s.Handler(nil).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("snapshot: %d %s", recorder.Code, recorder.Body.String())
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-2073", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Existing evidence", Body: "Return an accepted receipt."},
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-2075", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "First untouched row", Body: "Use accepted evidence.", DependsOn: []string{"INL-2073"}},
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-2102", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Second untouched row", Body: "Use accepted evidence.", DependsOn: []string{"INL-2073"}},
	}})
	staffingTask, source := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Staff the team','assigned',?)`, staffingTask, f.po); err != nil {
			return err
		}
		if err := addMessage(tx, source, root, f.po, "root", "Assign capable registered workers to unchanged backlog scope.", "alpha", staffingTask); err != nil {
			return err
		}
		a, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		return f.s.enqueue(tx, a, "alpha", staffingTask, source, "assignment", "Staff the authorized project.")
	}); err != nil {
		t.Fatal(err)
	}
	// The first staffing turn registers its specialists after the second
	// request was queued. The second claim must see these committed facts.
	firstStaffingTask := newID()
	names := []string{"Model specialist", "Audio specialist", "Map specialist", "Cooperative gameplay specialist", "Feature completion specialist"}
	currentWorkers := []string{}
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','First approved staffing plan','assigned',?)`, firstStaffingTask, f.po); err != nil {
			return err
		}
		for _, name := range names {
			id := newID()
			if _, err := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, id, name); err != nil {
				return err
			}
			currentWorkers = append(currentWorkers, name, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := f.s.claim(map[string]bool{f.worker: true})
	if err != nil || claimed == nil || claimed.Task != staffingTask {
		t.Fatalf("ordinary staffing claim: %v %v", claimed, err)
	}
	text := claimed.Request.Instructions
	wanted := []string{snapshot, f.priorOrigin, "INL-2075 revision", "INL-2102 revision", "prerequisites=INL-2073", "not yet admitted", "work=", "recorded claims=0", "Typed snapshot staffing authorization is recorded: false", "already handed this saved snapshot", "First approved staffing plan", firstStaffingTask}
	for _, want := range append(wanted, currentWorkers...) {
		if !strings.Contains(text, want) {
			t.Fatalf("snapshot handoff missing %q:\n%s", want, text)
		}
	}
	persisted, err := scanJob(f.s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.id=?`, claimed.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err = persisted.decodeRequest(); err != nil || persisted.Request.Instructions != text {
		t.Fatalf("native launch request was not persisted: %v", err)
	}

	if strings.Count(text, snapshotRosterHeading) != 1 || strings.Contains(text, "\nRegistered project workers: ") {
		t.Fatal("late staffing claim did not replace its stale roster")
	}
	called := false
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		err := runtimeapi.StartThroughGate(ctx, func() error {
			called = req.Instructions == text
			return nil
		})
		return runtimeapi.Result{Text: "Scoped staffing facts received."}, err
	})
	if err := f.s.runJob(context.Background(), runner, *claimed); err != nil || !called {
		t.Fatalf("ordinary native invocation did not receive the exact claimed instructions: %v", err)
	}

	if err := f.s.write(func(tx *sql.Tx) error {
		for _, mode := range []string{"foreign project", "isolated assignment", "stale goal"} {
			candidate := *claimed
			candidate.ID = newID() // Evaluate as a new claim, before native request identity is allocated.
			switch mode {
			case "foreign project":
				candidate.Project, candidate.Request.ProjectID = "elsewhere", "elsewhere"
			case "isolated assignment":
				candidate.Request.IsolatedDirectAssignment = true
			case "stale goal":
				if _, err := tx.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					return err
				}
			}
			if projected, err := snapshotPlanningContext(tx, candidate); err != nil || projected != "" {
				t.Fatalf("%s received snapshot scope: %q, err=%v", mode, projected, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
