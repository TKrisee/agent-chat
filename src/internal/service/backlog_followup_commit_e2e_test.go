package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotFollowupCommitsWorkAndNextPlanningWake(t *testing.T) {
	f := newFastHandoffE2E(t)
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	const remediation = "Resolve remaining fixture evidence."
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case runtimeapi.BacklogPlanKind:
			issue := req.BacklogPlan.Issues[0]
			return runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "plan_backlog_issue", BacklogIssueID: issue.ID, BacklogIssueRevision: issue.Revision,
				BacklogDisposition: "ready", Recipient: f.worker, Title: "Collect fixture evidence", Body: "Return the original evidence.",
			}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if strings.Contains(req.Instructions, remediation) {
				<-ctx.Done()
				return runtimeapi.Result{}, ctx.Err()
			}
			return runtimeapi.Result{Text: "Original evidence collected."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Original evidence accepted."}}}, nil
		case "po_followup":
			if strings.Contains(req.Instructions, "Continue planning the original parent assignment.") {
				return runtimeapi.Result{Text: "Waiting for the remediation already admitted."}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Remediate fixture evidence", Body: remediation},
				{Type: "report_progress", Project: "alpha", Recipient: root, Body: "The accepted evidence is preserved; remediation is queued separately."},
			}}, nil
		default:
			return runtimeapi.Result{}, fmt.Errorf("unexpected job %s", req.Kind)
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	id := newID()
	data := url.Values{
		"id": {id}, "source_project": {"fixture-project"}, "pagination_complete": {"true"},
		"issue_id": {"INL-1234"}, "revision": {"r1"}, "title": {"Collect evidence"},
		"status": {"open"}, "state_type": {"unstarted"}, "description": {"Scoped fixture."},
	}
	req := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("snapshot: %d %s", rec.Code, rec.Body.String())
	}
	var parent, source string
	if err := f.s.db.QueryRow(`SELECT parent_id FROM backlog_snapshots WHERE id=?`, id).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN po_followups follow ON follow.source_id=j.source_id
		JOIN jobs snapshot ON snapshot.id=follow.trigger_id
		WHERE j.task_id=? AND j.kind='po_followup' AND j.status='completed' AND snapshot.kind='po_backlog_plan'`, parent)
	var diagnostic string
	if err := f.s.db.QueryRow(`SELECT COALESCE(j.diagnostic,'') FROM jobs j JOIN po_followups f ON f.source_id=j.source_id JOIN jobs snapshot ON snapshot.id=f.trigger_id WHERE j.task_id=? AND snapshot.kind='po_backlog_plan'`, parent).Scan(&diagnostic); err != nil || diagnostic != "" {
		t.Fatalf("snapshot followup result did not commit: %q, %v", diagnostic, err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.kind='work' AND t.title='Remediate fixture evidence' AND j.status='running'`)
	if err := f.s.db.QueryRow(`SELECT wake.source_id FROM po_planning_wakes wake JOIN jobs j ON j.source_id=wake.source_id WHERE j.task_id=?`, parent).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		_, err = f.s.runtimeContext(tx, po, "alpha", parent, "", "po_followup", source)
		return err
	}); err != nil {
		t.Fatalf("persisted next wake has no valid snapshot context: %v", err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		wake, err := readPOFollowup(tx, source)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("SAVEPOINT verify_applying_trigger"); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='running',result=NULL WHERE id=?`, wake.trigger); err != nil {
			return err
		}
		for _, probe := range []struct {
			id   string
			want bool
		}{{"", false}, {newID(), false}, {wake.trigger, true}} {
			got, err := backlogFollowupAssignmentCurrent(tx, po, "alpha", parent, source, probe.id, wake)
			if err != nil || got != probe.want {
				return fmt.Errorf("applying trigger validation = %v, want %v (%v)", got, probe.want, err)
			}
		}
		_, err = tx.Exec("ROLLBACK TO verify_applying_trigger")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN po_planning_wakes wake ON wake.source_id=j.source_id WHERE j.task_id=? AND j.status='completed' AND COALESCE(j.diagnostic,'')=''`, parent)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.kind='work' AND t.title='INL-1234 Collect fixture evidence' AND j.status='completed'`)
}
