package service

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStaffingArchivePreservesBothRealReadbacks(t *testing.T) {
	t.Run("accepted readbacks", func(t *testing.T) { exerciseStaffingArchive(t, false) })
	t.Run("effective snapshot owner", func(t *testing.T) { exerciseStaffingArchive(t, true) })
}

func exerciseStaffingArchive(t *testing.T, effectiveOwner bool) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	var lastResponse string
	post := func(path, body string) int {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, r)
		lastResponse = w.Body.String()
		if w.Code >= 400 {
			t.Logf("HTTP %d: %s", w.Code, w.Body.String())
		}
		return w.Code
	}
	type plan struct{ origin, task, job, worker, continuation, receipt string }
	setup := func(parent, name string) (p plan) {
		t.Helper()
		p.origin = newID()
		if got := post("/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, p.origin, parent, "Staff the project using the current team.")); got != 201 {
			t.Fatalf("root intake HTTP %d", got)
		}
		rootJob := claimBacklogStep(t, f.s, "operator_message")
		completeBacklogStep(t, f.s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "delegate", Project: "alpha", Title: name + " staffing", Body: "Appoint a specialist and preserve the independent readback."},
		}})
		assignment := claimBacklogStep(t, f.s, "assignment")
		p.task, p.job = assignment.Task, assignment.ID
		completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "create_worker", Title: name},
			{Type: "queue_work_item", Recipient: f.worker, Title: name + " readback", Body: "Read the approved evidence.", PlanKey: "readback"},
			{Type: "queue_work_item", Recipient: name, Title: name + " deferred", Body: "Check the separate verified fixture.", PlanKey: "deferred", PlanBlockedReason: "Awaiting scoped input."},
		}})
		work := claimBacklogStep(t, f.s, "work")
		completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Actual readback."})
		review := claimBacklogStep(t, f.s, "review")
		completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted readback."},
		}})
		if err := f.s.db.QueryRow("SELECT id FROM agents WHERE project_id='alpha' AND name=?", name).Scan(&p.worker); err != nil {
			t.Fatalf("worker registration: %v", err)
		}
		if err := f.s.db.QueryRow("SELECT message_id FROM accepted_task_reports WHERE job_id=?", review.ID).Scan(&p.receipt); err != nil {
			t.Fatalf("accepted receipt: %v", err)
		}
		if err := f.s.db.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'", p.task).Scan(&p.continuation); err != nil {
			t.Fatalf("accepted-child continuation: %v", err)
		}
		if _, err := f.s.db.Exec("UPDATE jobs SET next_at=9223372036854775807 WHERE id=?", p.continuation); err != nil {
			t.Fatal(err)
		}
		return p
	}
	canonical := setup("", "CanonicalSpecialist")
	duplicate := setup(canonical.origin, "DuplicateSpecialist")
	id := newID()
	endpoint := "/api/projects/alpha/archive-duplicate-staffing"
	archive := func(continuation, reason string) int {
		return post(endpoint, fmt.Sprintf(`{"id":%q,"canonical_task_id":%q,"duplicate_task_id":%q,"duplicate_continuation_id":%q,"note":%q,"workers":[{"canonical_id":%q,"duplicate_id":%q}]}`,
			id, canonical.task, duplicate.task, continuation, reason, canonical.worker, duplicate.worker))
	}
	const reason = "Preserve the accepted readbacks and keep the original appointment."
	if effectiveOwner {
		snapshot, grant := newID(), newID()
		if got := post("/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q}`, grant, "/backlog alpha --snapshot\nThe PO may staff its team and assign the accepted backlog.")); got != 201 {
			t.Fatalf("snapshot grant HTTP %d", got)
		}
		form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
		for _, issue := range []string{"INL-1234", "INL-1235"} {
			for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue, "status": "Open", "state_type": "unstarted", "description": "Scoped."} {
				form.Add(k, v)
			}
		}
		request := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, request)
		if w.Code != 202 {
			t.Fatalf("snapshot HTTP %d: %s", w.Code, w.Body.String())
		}
		plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
		completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "plan_backlog_issue", BacklogIssueID: "INL-1234", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Evidence", Body: "Return evidence."},
			{Type: "plan_backlog_issue", BacklogIssueID: "INL-1235", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Dependency row", Body: "Use accepted evidence.", DependsOn: []string{"INL-1234"}},
		}})
		work := claimBacklogStep(t, f.s, "work")
		command := "/backlog-staff alpha " + snapshot + " " + grant + "\nAssign the waiting row to the specialist."
		if got := post("/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"reply_to":%q}`, newID(), command, duplicate.origin)); got != 201 {
			t.Fatalf("staffing command HTTP %d", got)
		}
		staff, err := f.s.claim(map[string]bool{work.Agent: true})
		if err != nil || staff == nil || staff.Kind != runtimeapi.SnapshotStaffingKind {
			t.Fatalf("staffing claim: %v %v", staff, err)
		}
		completeBacklogStep(t, f.s, *staff, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: runtimeapi.ReassignSnapshotRowAction, Project: "alpha", Title: "INL-1235", Body: "r1", Task: f.worker, Recipient: duplicate.worker},
		}})
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM snapshot_staffing_current owner
			JOIN backlog_snapshot_issues i ON i.snapshot_id=owner.snapshot_id AND i.issue_id=owner.issue_id
			WHERE owner.snapshot_id=? AND owner.issue_id='INL-1235' AND owner.new_worker_id=? AND i.worker_id=? AND i.child_id IS NULL`,
			snapshot, duplicate.worker, f.worker)
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE agent_id=?", duplicate.worker)
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM persistent_agent_workspaces WHERE agent_id=?", duplicate.worker)
		if got := archive(duplicate.continuation, reason); got != 409 || !strings.Contains(lastResponse, "current owner of an unadmitted snapshot issue") {
			t.Fatalf("effective owner archive HTTP %d: %s", got, lastResponse)
		}
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM staffing_duplicate_archives WHERE request_id=?", id)
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM snapshot_staffing_changes WHERE snapshot_id=? AND new_worker_id=?", snapshot, duplicate.worker)
		waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM accepted_task_reports WHERE message_id IN (?,?)", canonical.receipt, duplicate.receipt)
		return
	}

	if got := archive("", reason); got != 409 {
		t.Fatalf("unmatched pending continuation HTTP %d", got)
	}
	if _, err := f.s.db.Exec("INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at) VALUES(?,1,1)", duplicate.continuation); err != nil {
		t.Fatal(err)
	}
	if got := archive(duplicate.continuation, reason); got != 409 {
		t.Fatalf("attempted continuation HTTP %d", got)
	}
	if _, err := f.s.db.Exec("DELETE FROM job_attempt_timing WHERE job_id=?", duplicate.continuation); err != nil {
		t.Fatal(err)
	}
	if got := archive(duplicate.continuation, reason); got != 200 {
		t.Fatalf("archive HTTP %d", got)
	}
	if got := archive(duplicate.continuation, reason); got != 200 {
		t.Fatalf("replay HTTP %d", got)
	}
	if got := archive(duplicate.continuation, "Changed reason."); got != 409 {
		t.Fatalf("conflicting replay HTTP %d", got)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='pending'", canonical.continuation)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND result IS NULL", duplicate.continuation)
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM accepted_task_reports WHERE message_id IN (?,?)", canonical.receipt, duplicate.receipt)
	waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM project_team_retired WHERE staffing_archive_id=?", id)
	if _, err := f.s.db.Exec("UPDATE jobs SET next_at=0 WHERE id=?", canonical.continuation); err != nil {
		t.Fatal(err)
	}
	next := claimBacklogStep(t, f.s, "po_followup")
	if next.ID != canonical.continuation {
		t.Fatalf("canonical continuation lost: %s", next.ID)
	}
	if err := f.s.write(f.s.reconcileIndependentParentOutcomes); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup'", duplicate.task)

	timing := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(timing, httptest.NewRequest("GET", "/api/jobs/"+duplicate.continuation+"/timing", nil))
	verifyTiming := exec.Command("jq", "-e", `.status=="superseded" and .attempts==[] and .settled_at!=null`)
	verifyTiming.Stdin = timing.Body
	if err := verifyTiming.Run(); timing.Code != 200 || err != nil {
		t.Fatalf("archived continuation audit: %d %v", timing.Code, err)
	}

	state := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(state, httptest.NewRequest("GET", "/api/state", nil))
	jq := exec.Command("jq", "-e", "--arg", "d", duplicate.worker, "--arg", "c", canonical.worker,
		`any(.agents[]; .id == $d and .retired == true) and any(.agents[]; .id == $c and (.retired // false)==false)`)
	jq.Stdin = state.Body
	if err := jq.Run(); state.Code != 200 || err != nil {
		t.Fatalf("archived roster projection: %d %v", state.Code, err)
	}
}

func TestStaffingArchiveMigratesExistingTaskAndTeamMarkers(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	dir := s.dir
	reset, retirement := newID(), newID()
	err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, reset, operator, root, "operator", "Old reset receipt.", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_team_resets VALUES(?,'alpha',?,?,(SELECT seq FROM messages WHERE id=?))`, reset, po, po, reset); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO operator_task_retirements SELECT ?,?,j.id,'Old task retirement',1 FROM jobs j WHERE j.task_id=? AND j.kind='assignment'`, retirement, task, task); err != nil {
			return err
		}
		_, err := tx.Exec(`DROP TABLE project_team_retired;
			CREATE TABLE project_team_retired(kind TEXT NOT NULL,id TEXT NOT NULL,reset_id TEXT,
				task_retirement_id TEXT,PRIMARY KEY(kind,id));
			INSERT INTO project_team_retired VALUES('task',?,NULL,?),('agent',?,?,NULL)`, task, retirement, worker, reset)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	reopened := openTest(t, dir)
	defer reopened.Close()
	waitProjectPlanCount(t, reopened, 1, "SELECT count(*) FROM project_team_retired WHERE kind='task' AND id=? AND task_retirement_id=? AND staffing_archive_id IS NULL", task, retirement)
	waitProjectPlanCount(t, reopened, 1, "SELECT count(*) FROM project_team_retired WHERE kind='agent' AND id=? AND reset_id=? AND staffing_archive_id IS NULL", worker, reset)
}
