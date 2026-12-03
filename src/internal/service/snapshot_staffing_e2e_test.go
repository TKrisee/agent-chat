package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotStaffingOperatorGrantKeepsDependencyAndStartsSpecialist(t *testing.T) {
	for _, mode := range []string{"accepted", "late row", "native timeout", "prelaunch goal change"} {
		t.Run(mode, func(t *testing.T) { exerciseSnapshotStaffing(t, mode) })
	}
}

func exerciseSnapshotStaffing(t *testing.T, mode string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	handler := f.s.Handler(nil)
	postRoot := func(id, text, replyTo string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"reply_to":%q}`, id, text, replyTo)
		r := httptest.NewRequest("POST", "/api/messages", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("Root message status=%d want %d: %s", w.Code, want, w.Body.String())
		}
	}
	grant := newID()
	postRoot(grant, "/backlog alpha --snapshot\nThe PO may staff its team and assign the accepted backlog.", "", 201)
	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-1234", "INL-1235"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue, "status": "Open", "state_type": "unstarted", "description": "Scoped."} {
			form.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(w, r)
	if w.Code != 202 {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body.String())
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1234", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Evidence", Body: "Return evidence."},
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1235", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Dependent", Body: "Use the accepted evidence.", DependsOn: []string{"INL-1234"}},
	}})
	work := claimBacklogStep(t, f.s, "work")
	claim := func(kind string, active map[string]bool) job {
		t.Helper()
		for i := 0; i < 6; i++ {
			next, err := f.s.claim(active)
			if err != nil || next == nil {
				t.Fatalf("claim %s: %v", kind, err)
			}
			if next.Kind == kind {
				return *next
			}
			if next.Kind != "po_followup" {
				t.Fatalf("unexpected %s predecessor: %s", kind, next.Kind)
			}
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{})
		}
		t.Fatalf("no %s claim", kind)
		return job{}
	}
	active := map[string]bool{work.Agent: true}
	appoint := func(name string) (string, string) {
		t.Helper()
		appointment := newID()
		postRoot(appointment, "Appoint "+name+" for accepted scope.", "", 201)
		rootJob := claim("operator_message", active)
		completeBacklogStep(t, f.s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Appoint " + name, Body: "Appoint the specialist and preserve existing backlog work."}}})
		poJob := claim("assignment", active)
		completeBacklogStep(t, f.s, poJob, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: name}}})
		var specialist string
		if err := f.s.db.QueryRow("SELECT id FROM agents WHERE name=? AND project_id='alpha'", name).Scan(&specialist); err != nil {
			t.Fatal(err)
		}
		return appointment, specialist
	}
	appointment, specialist := appoint("Specialist")
	postRoot(newID(), "/backlog-staff alpha "+snapshot+" "+newID(), appointment, 409)
	command := "/backlog-staff alpha " + snapshot + " " + grant + "\nMatch the dependent row to the specialist."
	approval := newID()
	postRoot(approval, command, appointment, 201)
	postRoot(approval, command, appointment, 200)
	postRoot(newID(), command, appointment, 201)
	staff := claim(runtimeapi.SnapshotStaffingKind, active)
	if staff.Agent != f.po || staff.Source != approval || !strings.Contains(staff.Request.Instructions, "INL-1235") || !strings.Contains(staff.Request.Instructions, specialist) {
		t.Fatalf("staffing request missing provenance or inventory: %+v", staff.Request)
	}
	action := runtimeapi.Action{Type: runtimeapi.ReassignSnapshotRowAction, Project: "alpha", Title: "INL-1235", Body: "r1", Task: f.worker, Recipient: specialist}
	bad := action
	bad.Title = "INL-1234"
	if err := f.s.write(func(tx *sql.Tx) error {
		return f.s.applySnapshotStaffing(tx, staff, runtimeapi.Result{Actions: []runtimeapi.Action{action, bad}}, nil)
	}); err == nil {
		t.Fatal("staffing changed a materialized row")
	}
	var applied int
	if err := f.s.db.QueryRow("SELECT count(*) FROM snapshot_staffing_changes").Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("invalid result left partial staffing effects: %d %v", applied, err)
	}
	initialOwner := f.worker
	expectedStatus := "completed"
	started := false
	run := func(ctx context.Context, result runtimeapi.Result, fail func() error) error {
		return f.s.runJob(ctx, fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			if fail != nil {
				if err := fail(); err != nil {
					return runtimeapi.Result{}, err
				}
			}
			return result, nil
		}), staff)
	}
	switch mode {
	case "accepted":
		initialOwner = specialist
		if err := run(context.Background(), runtimeapi.Result{Actions: []runtimeapi.Action{action, action}}, nil); err != nil {
			t.Fatal(err)
		}
	case "late row":
		admitDuringTurn := func() error {
			return f.s.write(func(tx *sql.Tx) error {
				// Arrange the prerequisite acceptance just after the staffing provider has started.
				if _, err := tx.Exec("UPDATE tasks SET status='completed' WHERE id=?", work.Task); err != nil {
					return err
				}
				if _, err := tx.Exec("UPDATE jobs SET status='completed' WHERE id=?", work.ID); err != nil {
					return err
				}
				return f.s.admitBacklogReady(tx, snapshot)
			})
		}
		if err := run(context.Background(), runtimeapi.Result{Actions: []runtimeapi.Action{action}}, admitDuringTurn); err != nil {
			t.Fatal(err)
		}
	case "native timeout":
		expectedStatus = "uncertain"
		rejected := fastHandoffTestRunner(func(context.Context, runtimeapi.Request) (runtimeapi.Result, error) {
			return runtimeapi.Result{}, runtimeapi.CapacityError{RetryAfter: time.Nanosecond}
		})
		if err := f.s.runJob(context.Background(), rejected, staff); err != nil {
			t.Fatal(err)
		}
		retry := claim(runtimeapi.SnapshotStaffingKind, active)
		if retry.ID != staff.ID {
			t.Fatal("positive no-start capacity retry changed job identity")
		}
		staff = retry
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := run(ctx, runtimeapi.Result{}, func() error { cancel(); return errors.New("native deadline") }); err != nil {
			t.Fatal(err)
		}
	case "prelaunch goal change":
		if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
			t.Fatal(err)
		}
		if err := run(context.Background(), runtimeapi.Result{}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", f.revision); err != nil {
			t.Fatal(err)
		}
	}
	var jobState, parentState string
	if err := f.s.db.QueryRow(`SELECT j.status,t.status FROM jobs j JOIN backlog_snapshots b ON b.id=? JOIN tasks t ON t.id=b.parent_id WHERE j.id=?`, snapshot, staff.ID).Scan(&jobState, &parentState); err != nil || jobState != expectedStatus || parentState != "assigned" || started == (mode == "prelaunch goal change") {
		t.Fatalf("staffing: started=%v status=%s parent=%s err=%v", started, jobState, parentState, err)
	}
	if mode == "late row" {
		next := claim("work", nil)
		var owner string
		if err := f.s.db.QueryRow(`SELECT t.owner_id FROM backlog_snapshot_issues i JOIN tasks t ON t.id=i.child_id WHERE i.snapshot_id=? AND i.issue_id='INL-1235' AND t.id=?`, snapshot, next.Task).Scan(&owner); err != nil || owner != f.worker || next.Agent != owner {
			t.Fatalf("late result changed materialized row owner=%s agent=%s err=%v", owner, next.Agent, err)
		}
		return
	}
	verify := httptest.NewRecorder()
	handler.ServeHTTP(verify, httptest.NewRequest("GET", "/api/projects/alpha/backlog-snapshot", nil))
	jq := exec.Command("jq", "-e", fmt.Sprintf(`.items[] | select(.issue_id=="INL-1235") | .worker_id==%q and .original_worker_id==%q and (.child_id==null) and .dependencies==["INL-1234"]`, initialOwner, f.worker))
	jq.Stdin = strings.NewReader(verify.Body.String())
	if out, err := jq.CombinedOutput(); err != nil {
		t.Fatalf("snapshot view: %v %s %s", err, out, verify.Body.String())
	}
	_, senior := appoint("SeniorSpecialist")
	second := claim(runtimeapi.SnapshotStaffingKind, active)
	if second.Source == approval || !strings.Contains(second.Request.Instructions, senior) || !strings.Contains(second.Request.Instructions, "current worker "+initialOwner) {
		t.Fatal("new roster did not receive a refreshed assessment")
	}
	action.Task, action.Recipient = initialOwner, senior
	completeBacklogStep(t, f.s, second, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
	var turns int
	if err := f.s.db.QueryRow("SELECT count(*) FROM snapshot_staffing_turns WHERE snapshot_id=?", snapshot).Scan(&turns); err != nil || turns != 2 {
		t.Fatalf("staffing must run once per changed roster: %d %v", turns, err)
	}
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Evidence returned."})
	review := claim("review", nil)
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Evidence accepted."}}})
	var owner, brief string
	if err := f.s.db.QueryRow(`SELECT t.owner_id,i.brief FROM backlog_snapshot_issues i JOIN tasks t ON t.id=i.child_id WHERE i.snapshot_id=? AND i.issue_id='INL-1235'`, snapshot).Scan(&owner, &brief); err != nil || owner != senior || brief != "Use the accepted evidence." {
		t.Fatalf("dependent admission owner=%s brief=%s err=%v", owner, brief, err)
	}
	if next := claim("work", nil); next.Agent != senior {
		t.Fatalf("expected senior specialist to claim dependency-released row, got %s", next.Agent)
	}
}
