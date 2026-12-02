package service

import (
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotFollowupOfferRefreshesWorkerFenceBeforeFirstClaim(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	fenced := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO agents VALUES(?,'Soon fenced','worker','alpha','model','medium')`, fenced); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := newID()
	form := url.Values{
		"id": {snapshot}, "source_project": {"fixture-project"}, "pagination_complete": {"true"},
		"issue_id": {"INL-1234"}, "revision": {"r1"}, "title": {"Collect evidence"},
		"status": {"open"}, "state_type": {"unstarted"}, "description": {"Scoped fixture."},
	}
	req := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("snapshot: %d %s", rec.Code, rec.Body.String())
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "plan_backlog_issue", BacklogIssueID: "INL-1234", BacklogIssueRevision: "r1",
		BacklogDisposition: "ready", Recipient: f.worker, Title: "Collect", Body: "Return initial evidence.",
	}}})
	work := claimBacklogStep(t, f.s, "work")
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Initial evidence collected."})
	review := claimBacklogStep(t, f.s, "review")
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Initial evidence accepted."},
	}})

	// The production review has already queued the follow-up with the
	// formerly available worker in its roster. Record a fence before claim.
	var parent string
	if err := f.s.db.QueryRow(`SELECT b.parent_id FROM backlog_snapshots b JOIN jobs j ON j.task_id=b.parent_id
		WHERE b.id=? AND j.kind='po_followup' AND j.status='pending'`, snapshot).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	fenceJob, fenceTask, fenceSource := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','An earlier worker operation','blocked',?)`, fenceTask, fenced); err != nil {
			return err
		}
		if err := addMessage(tx, fenceSource, f.po, fenced, "po", "Earlier authorized operation.", "alpha", fenceTask); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, fenceJob, fenced, fenceTask, fenceSource, []byte("{}"))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	followup := claimBacklogStep(t, f.s, "po_followup")
	if followup.Task != parent {
		t.Fatalf("claim switched parent: %s", followup.Task)
	}
	var eligible, unavailable string
	for _, line := range strings.Split(followup.Request.Instructions, "\n") {
		if strings.HasPrefix(line, "Workers eligible for new independent assignments at claim: ") {
			eligible = line
		}
		if strings.HasPrefix(line, "Unavailable for new work: ") {
			unavailable = line
		}
	}
	if strings.Contains(followup.Request.Instructions, "Registered project workers: ") ||
		!strings.Contains(eligible, f.worker) || strings.Contains(eligible, fenced) ||
		!strings.Contains(unavailable, fenced) || !strings.Contains(unavailable, "uncertain work outcome") {
		t.Fatalf("bad worker availability: eligible=%q unavailable=%q", eligible, unavailable)
	}
	completeBacklogStep(t, f.s, followup, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Collect another authorized receipt", Body: "Read later evidence.",
	}}})
	var admitted, retained int
	if err := f.s.db.QueryRow(`SELECT
		(SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.kind='work' AND t.title='Collect another authorized receipt' AND j.agent_id=?),
		(SELECT count(*) FROM jobs WHERE id=? AND status='uncertain')`, f.worker, fenceJob).Scan(&admitted, &retained); err != nil || admitted != 1 || retained != 1 {
		t.Fatalf("eligible work admitted=%d uncertain work retained=%d err=%v", admitted, retained, err)
	}
}
