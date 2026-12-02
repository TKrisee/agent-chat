package service

import (
	"database/sql"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotAssignmentTransferBeforeFirstStart(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	oldWorker, alternate := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO agents VALUES(?,'Fenced worker','worker','alpha','model','medium'),(?,'Alternate worker','worker','alpha','model','medium')", oldWorker, alternate); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE messages SET text=? WHERE id=?", testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}

	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture-project"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-1234", "INL-1235"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue, "status": "Open", "state_type": "unstarted", "description": "Scoped."} {
			form.Add(k, v)
		}
	}
	req := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("snapshot: %d %s", rec.Code, rec.Body.String())
	}

	const brief = "Perform independent fixture work."
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1234", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Evidence", Body: "Return evidence."},
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1235", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: oldWorker, Title: "Independent", Body: brief},
	}})
	var child, original, originalSource string
	if err := f.s.db.QueryRow("SELECT i.child_id,j.id,j.source_id FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id WHERE i.snapshot_id=? AND i.issue_id='INL-1235'", snapshot).Scan(&child, &original, &originalSource); err != nil {
		t.Fatal(err)
	}
	fenceJob, fenceTask, fenceSource := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','Earlier operation','blocked',?)", fenceTask, oldWorker); err != nil {
			return err
		}
		if err := addMessage(tx, fenceSource, f.po, oldWorker, "po", "Earlier operation.", "alpha", fenceTask); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain','{}',0)", fenceJob, oldWorker, fenceTask, fenceSource)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	work := claimBacklogStep(t, f.s, "work")
	if work.Agent != f.worker {
		t.Fatalf("unexpected first claim %s", work.Agent)
	}
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Evidence collected."})
	review := claimBacklogStep(t, f.s, "review")
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Evidence accepted."}}})
	followup := claimBacklogStep(t, f.s, "po_followup")
	for _, field := range []string{"Existing snapshot work eligible for transfer before its first start:", child, original, oldWorker, alternate} {
		if !strings.Contains(followup.Request.Instructions, field) {
			t.Fatalf("missing transfer offer field %q", field)
		}
	}
	assignment := runtimeapi.Action{Type: runtimeapi.TransferSnapshotWorkAction, Project: "alpha", Task: child, Recipient: alternate}
	apply := func(action runtimeapi.Action) error {
		return f.s.write(func(tx *sql.Tx) error {
			po, err := getAgent(tx, f.po)
			if err != nil {
				return err
			}
			return f.s.transferSnapshotWork(tx, followup, po, action)
		})
	}
	invalid := assignment
	invalid.Task = fenceTask
	if err := apply(invalid); err == nil {
		t.Fatal("uncertain work transferred")
	}
	if _, err := f.s.db.Exec("INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at) VALUES(?,1,1)", original); err != nil {
		t.Fatal(err)
	}
	if err := apply(assignment); err == nil {
		t.Fatal("previously claimed dispatch transferred")
	}
	if _, err := f.s.db.Exec("DELETE FROM job_attempt_timing WHERE job_id=?", original); err != nil {
		t.Fatal(err)
	}
	invalid = assignment
	invalid.Recipient = oldWorker
	if err := apply(invalid); err == nil {
		t.Fatal("fenced destination accepted")
	}

	if _, err := f.s.db.Exec(`INSERT INTO backlog_distinct_scopes
		(request_id,snapshot_id,issue_id,revision,worker_id,work_title,brief,plan_job_id)
		VALUES(?,?,'INL-1235','r1',?,'Independent',?,?)`, originalSource, snapshot, oldWorker, brief, plan.ID); err != nil {
		t.Fatal(err)
	}
	if err := apply(assignment); err == nil {
		t.Fatal("worker-bound distinct-scope grant transferred")
	}
	if _, err := f.s.db.Exec("DELETE FROM backlog_distinct_scopes WHERE request_id=?", originalSource); err != nil {
		t.Fatal(err)
	}

	completeBacklogStep(t, f.s, followup, runtimeapi.Result{Actions: []runtimeapi.Action{assignment}})
	var replacement string
	if err := f.s.db.QueryRow("SELECT new_job_id FROM snapshot_work_transfers WHERE old_job_id=? AND child_id=? AND snapshot_id=? AND old_worker_id=? AND new_worker_id=? AND transfer_job_id=?", original, child, snapshot, oldWorker, alternate, followup.ID).Scan(&replacement); err != nil {
		var diagnostic string
		_ = f.s.db.QueryRow("SELECT diagnostic FROM jobs WHERE id=?", followup.ID).Scan(&diagnostic)
		t.Fatalf("transfer not recorded: %v diagnostic %q", err, diagnostic)

	}
	replays := make(chan error, 2)
	for range 2 {
		go func() { replays <- apply(assignment) }()
	}
	for range 2 {
		if err := <-replays; err != nil {
			t.Fatalf("idempotent replay: %v", err)
		}
	}
	invalid = assignment
	invalid.Recipient = f.worker
	if err := apply(invalid); err == nil {
		t.Fatal("conflicting replay moved assignment")
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND child_id=? AND worker_id=?", snapshot, child, oldWorker)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND task_id=? AND source_id=? AND status='completed' AND kind=? AND result IS NULL", original, child, originalSource, supersededSnapshotWork)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'", child)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND owner_id=? AND status='queued'", child, alternate)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM clean_workspace_jobs WHERE job_id=?", replacement)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain' AND result IS NULL", fenceJob)

	checkHTTP := func(path, filter string) {
		t.Helper()
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		jq := exec.Command("jq", "-e", "--arg", "old", original, "--arg", "new", replacement, filter)
		jq.Stdin = w.Body
		if err := jq.Run(); w.Code != 200 || err != nil {
			t.Fatalf("readback %s: HTTP %d jq %v", path, w.Code, err)
		}
	}
	checkHTTP("/api/jobs/"+original+"/timing", `.status == "superseded" and .superseded_by_job_id == $new and .attempts == []`)
	checkHTTP("/api/jobs/"+replacement+"/timing", `.status == "pending" and .supersedes_job_id == $old and .attempts == []`)
	checkHTTP("/api/state", `any(.jobs[]; .id == $old and .kind == "work" and .status == "superseded" and .superseded == true)`)

	newWork := claimBacklogStep(t, f.s, "work")
	if newWork.ID != replacement || newWork.Agent != alternate || newWork.Task != child {
		t.Fatalf("replacement job mismatch: id=%s owner=%s task=%s", newWork.ID, newWork.Agent, newWork.Task)
	}
	if _, clean, err := f.s.prepareCleanWorkspace(newWork); !clean || err != nil {
		t.Fatalf("fresh workspace preparation: clean=%t err=%v", clean, err)
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM job_attempt_timing WHERE job_id=?", original)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM job_attempt_timing WHERE job_id=?", replacement)
}
