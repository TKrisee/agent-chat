package service

import (
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

type stallFixture struct {
	fastHandoffE2E
	second, snapshot, parent string
}

// newStallFixture saves a backlog snapshot through the real intake and
// planner. Issue i is planned ready for worker assign[i]: 0 is the fixture
// worker and 1 a second project worker.
func newStallFixture(t *testing.T, assign ...int) stallFixture {
	t.Helper()
	f := stallFixture{fastHandoffE2E: newFastHandoffE2E(t), second: newID(), snapshot: newID()}
	workers := []string{f.worker, f.second}
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO agents VALUES(?,'Second','worker','alpha','model','medium')`, f.second); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {f.snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	issues := []string{"INL-7001", "INL-7002"}[:len(assign)]
	for _, issue := range issues {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": "Fixture " + issue, "status": "open", "state_type": "unstarted", "description": "Scoped fixture."} {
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
	var actions []runtimeapi.Action
	for i, issue := range issues {
		actions = append(actions, runtimeapi.Action{Type: "plan_backlog_issue", BacklogIssueID: issue, BacklogIssueRevision: "r1",
			BacklogDisposition: "ready", Recipient: workers[assign[i]], Title: "Collect " + issue, Body: "Return evidence for " + issue + "."})
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: actions})
	if err := f.s.db.QueryRow(`SELECT parent_id FROM backlog_snapshots WHERE id=?`, f.snapshot).Scan(&f.parent); err != nil {
		t.Fatal(err)
	}
	return f
}

func stallCount(t *testing.T, s *Service, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// claim runs the real scheduler claim; a claim pass may settle a stale
// control job without returning one.
func (f stallFixture) claim(t *testing.T, kind string) job {
	t.Helper()
	for i := 0; i < 4; i++ {
		next, err := f.s.claim(nil)
		if err != nil {
			t.Fatal(err)
		}
		if next == nil {
			continue
		}
		if next.Kind != kind {
			t.Fatalf("want %s, claimed %s", kind, next.Kind)
		}
		return *next
	}
	t.Fatalf("want %s, nothing claimable", kind)
	return job{}
}

func (f stallFixture) childJob(t *testing.T, issue string) string {
	t.Helper()
	var id string
	if err := f.s.db.QueryRow(`SELECT j.id FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id AND j.kind='work'
		WHERE i.snapshot_id=? AND i.issue_id=?`, f.snapshot, issue).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f stallFixture) work(t *testing.T, issue string) {
	t.Helper()
	work := f.claim(t, "work")
	if work.ID != f.childJob(t, issue) {
		t.Fatalf("claimed %s, want work for %s", work.ID, issue)
	}
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Evidence for " + issue + " collected."})
}

func (f stallFixture) accept(t *testing.T) {
	t.Helper()
	review := f.claim(t, "review")
	var worker string
	if err := f.s.db.QueryRow(`SELECT agent_id FROM jobs WHERE task_id=? AND kind='work'`, review.Task).Scan(&worker); err != nil {
		t.Fatal(err)
	}
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: worker}, {Type: "report", Body: "Evidence accepted."},
	}})
}

// fence records an uncertain operation of the worker outside the snapshot.
func (f stallFixture) fence(t *testing.T, worker string) string {
	t.Helper()
	id, task, source := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','An earlier worker operation','blocked',?)`, task, worker); err != nil {
			return err
		}
		if err := addMessage(tx, source, f.po, worker, "po", "Earlier authorized operation.", "alpha", task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'work','uncertain','{}',0)`, id, worker, task, source)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// settle resolves an uncertain operation the way an operator review does.
func (f stallFixture) settle(t *testing.T, fence string) {
	t.Helper()
	if _, err := f.s.db.Exec(`UPDATE jobs SET status='completed',diagnostic='Reviewed: no effect.' WHERE id=?`, fence); err != nil {
		t.Fatal(err)
	}
}

// rejectedFollowup is a proposal the service rejects and rolls back.
var rejectedFollowup = runtimeapi.Result{Actions: []runtimeapi.Action{{
	Type: "queue_work_item", Project: "other", Title: "Unapplied work", Body: "Outside the project.",
}}}

// reject completes a claimed parent follow-up with the rejected proposal.
// With again, the same follow-up is replayed for the same state.
func (f stallFixture) reject(t *testing.T, followup job, again bool) {
	t.Helper()
	if again {
		if _, err := f.s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.parent); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec(`UPDATE jobs SET status='running',diagnostic=NULL,result=NULL WHERE id=?`, followup.ID); err != nil {
			t.Fatal(err)
		}
	}
	if followup.Task != f.parent {
		t.Fatalf("follow-up for %s, want parent", followup.Task)
	}
	completeBacklogStep(t, f.s, followup, rejectedFollowup)
}

type stallLedger struct{ notices, messages, jobs, rootWakes int }

func (f stallFixture) ledger(t *testing.T) stallLedger {
	t.Helper()
	return stallLedger{
		notices:   stallCount(t, f.s, `SELECT count(*) FROM workflow_notices`),
		messages:  stallCount(t, f.s, `SELECT count(*) FROM messages`),
		jobs:      stallCount(t, f.s, `SELECT count(*) FROM jobs`),
		rootWakes: stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE agent_id=? AND task_id=? AND kind='task_blocked'`, root, f.parent),
	}
}

// reconcileTwiceUnchanged runs the startup and post-completion reconciliation
// twice each and requires that neither adds a notice, message, job or wake.
func (f stallFixture) reconcileTwiceUnchanged(t *testing.T) {
	t.Helper()
	before := f.ledger(t)
	for i := 0; i < 2; i++ {
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileAfterCompletion(tx, "alpha") }); err != nil {
			t.Fatal(err)
		}
	}
	if after := f.ledger(t); after != before {
		t.Fatalf("reconcile changed the ledger: before=%+v after=%+v", before, after)
	}
}

func (f stallFixture) notices(t *testing.T, prefix string) int {
	t.Helper()
	return stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key LIKE ?||':'||?||':%'`, prefix, f.parent)
}

// scopedWakes counts fenced-stall messages in the operator and Root room.
func (f stallFixture) scopedWakes(t *testing.T) int {
	t.Helper()
	return stallCount(t, f.s, `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND room_id=? AND task_id=?
		AND instr(text,'Saved backlog work for a task is waiting')>0`, operator, directRoom(operator, root), f.parent)
}

func (f stallFixture) parentStatus(t *testing.T) string {
	t.Helper()
	var status string
	if err := f.s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, f.parent).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// exhaust answers every pending parent follow-up, the first with the given
// result and the rest with no action, and returns the last one.
func (f stallFixture) exhaust(t *testing.T, first runtimeapi.Result) job {
	t.Helper()
	var last job
	for i := 0; ; i++ {
		if stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'`, f.parent) == 0 {
			break
		}
		if i == 6 {
			t.Fatal("follow-ups did not end")
		}
		last = f.claim(t, "po_followup")
		if last.Task != f.parent {
			t.Fatalf("claimed follow-up for %s", last.Task)
		}
		result := runtimeapi.Result{Text: "No further action."}
		if i == 0 {
			result = first
		}
		completeBacklogStep(t, f.s, last, result)
	}
	if last.ID == "" {
		t.Fatal("no follow-up ran")
	}
	return last
}

// (A) Every child is done and the final follow-up chooses no action twice.
// Before the fix the parent stayed assigned with nothing pending, no hold and
// no wake.
func TestSnapshotFinalItemStallWakesOnceAfterExhaustedFollowups(t *testing.T) {
	f := newStallFixture(t, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	f.accept(t)
	last := f.exhaust(t, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "report_progress", Recipient: "root", Body: "All saved backlog work is accepted; no next action is chosen."},
	}})

	pending := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE status IN ('pending','submitted','running')
		AND (task_id=? OR task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?)) AND agent_id<>?`, f.parent, f.parent, root)
	if status := f.parentStatus(t); status != "blocked" || pending != 0 {
		t.Fatalf("final follow-up left parent %s with %d pending PO/worker jobs; want blocked with a wake", status, pending)
	}
	if n := f.notices(t, "backlog-stall"); n != 1 {
		t.Fatalf("stall notices = %d, want 1", n)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "blocked:"+last.ID); n != 1 {
		t.Fatalf("blocked notices = %d, want 1", n)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "backlog-followup-ended:"+last.ID); n != 0 {
		t.Fatal("stalled parent still announced that eligible work can continue")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
		WHERE n.event_key LIKE 'backlog-stall:%' AND instr(m.text,'no child job is pending or running')>0 AND instr(m.text,'INL-')=0 AND instr(m.text,'fixture')=0`); n != 1 {
		t.Fatal("stall notice does not name the generic reason")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN task_internal_wakes w ON w.source_id=j.source_id
		WHERE j.agent_id=? AND j.task_id=? AND j.kind='task_blocked' AND j.status='pending'`, root, f.parent); n != 1 {
		t.Fatalf("root wakes = %d, want 1", n)
	}
	f.reconcileTwiceUnchanged(t)
}

// (B) Every remaining child is pending behind an uncertain job of its own
// worker and the follow-up is rejected: one scoped wake, no block, and
// reconciliation adds nothing.
func TestSnapshotFinalItemStallFencedChildrenGetOneScopedWake(t *testing.T) {
	f := newStallFixture(t, 0, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	fence := f.fence(t, f.worker)
	f.accept(t)
	followup := f.claim(t, "po_followup")
	f.reject(t, followup, false)

	if status := f.parentStatus(t); status != "assigned" {
		t.Fatalf("parent %s, want assigned", status)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
		WHERE n.event_key LIKE 'backlog-fenced:'||?||':%' AND instr(m.text,'1 never-started child items cannot start now ("INL-7002 Collect INL-7002")')>0
		AND instr(m.text,?)>0 AND instr(m.text,'transfer the work, wait for the fence to settle, or restaff')>0`, f.parent, fence); n != 1 {
		t.Fatalf("scoped fenced notices = %d, want 1", n)
	}
	if n := f.scopedWakes(t); n != 1 {
		t.Fatalf("operator/Root scoped wakes = %d, want 1", n)
	}
	if n := f.notices(t, "backlog-stall") + stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "blocked:"+followup.ID); n != 0 {
		t.Fatalf("fenced parent was blocked (%d)", n)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id IN (?,?) AND status IN ('pending','uncertain')`, f.childJob(t, "INL-7002"), fence); n != 2 {
		t.Fatal("fenced child or its fence changed")
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		status, err := f.s.statusSnapshot(tx)
		if err == nil && (!strings.Contains(status, "saved_backlog_worker task=\""+f.parent+"\" owner=\""+f.po+"\"") ||
			!strings.Contains(status, "reason=uncertain_worker_outcome fenced_job=\""+fence+"\"")) {
			t.Fatalf("status does not link the worker fence and backlog owner:\n%s", status)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.reconcileTwiceUnchanged(t)
}

// (C) A child of another worker can still be claimed: the rejected follow-up
// takes the continue path and that child still runs to an accepted outcome.
func TestSnapshotFinalItemStallKeepsClaimableChildRunning(t *testing.T) {
	f := newStallFixture(t, 0, 1)
	defer f.s.Close()
	f.work(t, "INL-7001")
	fence := f.fence(t, f.second)
	f.accept(t)
	followup := f.claim(t, "po_followup")
	// While the follow-up runs the fence settles; a provider capacity retry
	// delays the independent child, which stays claimable.
	f.settle(t, fence)
	other := f.childJob(t, "INL-7002")
	if _, err := f.s.db.Exec(`UPDATE jobs SET next_at=next_at+3600000 WHERE id=?`, other); err != nil {
		t.Fatal(err)
	}
	f.reject(t, followup, false)

	if status := f.parentStatus(t); status != "assigned" {
		t.Fatalf("parent %s, want assigned", status)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "backlog-followup-ended:"+followup.ID); n != 1 {
		t.Fatal("continue notice missing")
	}
	if n := f.notices(t, "backlog-stall") + f.notices(t, "backlog-fenced") + f.scopedWakes(t) +
		stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "blocked:"+followup.ID); n != 0 {
		t.Fatalf("runnable parent escalated (%d)", n)
	}
	if _, err := f.s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=?`, other); err != nil {
		t.Fatal(err)
	}
	f.work(t, "INL-7002")
	f.requireDelivered(t, "INL-7002")
	f.acceptAfterRejection(t, "INL-7002", followup)
}

// requireDelivered checks that the child's work completed with its result and
// its review is queued for the project owner.
func (f stallFixture) requireDelivered(t *testing.T, issue string) {
	t.Helper()
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs w JOIN tasks c ON c.id=w.task_id AND c.status='review'
		JOIN jobs r ON r.task_id=c.id AND r.kind='review' AND r.agent_id=? AND r.status='pending'
		WHERE w.id=? AND w.status='completed' AND w.result IS NOT NULL AND COALESCE(w.diagnostic,'')=''`, f.po, f.childJob(t, issue)); n != 1 {
		t.Fatalf("%s did not run to a delivered result", issue)
	}
}

// acceptAfterRejection has the PO accept the child after a rejected parent
// follow-up. The next parent round is triggered by that accepted review, never
// by the rejected follow-up, and the rejected proposal is not replayed.
func (f stallFixture) acceptAfterRejection(t *testing.T, issue string, rejected job) {
	t.Helper()
	var task string
	if err := f.s.db.QueryRow(`SELECT task_id FROM jobs WHERE id=?`, f.childJob(t, issue)).Scan(&task); err != nil {
		t.Fatal(err)
	}
	f.accept(t)
	if n := stallCount(t, f.s, `SELECT count(*) FROM tasks c JOIN accepted_task_reports a ON a.task_id=c.id WHERE c.id=? AND c.status='completed'`, task); n != 1 {
		t.Fatalf("%s was not accepted to a completed outcome", issue)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM po_followups f JOIN jobs next ON next.source_id=f.source_id AND next.task_id=? AND next.kind='po_followup' AND next.status='pending'
		JOIN accepted_task_reports a ON a.job_id=f.trigger_id AND a.task_id=?`, f.parent, task); n != 1 {
		t.Fatal("the next parent round is not triggered by the accepted review")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM po_followups WHERE trigger_id=?`, rejected.ID) +
		stallCount(t, f.s, `SELECT count(*) FROM tasks WHERE title='Unapplied work'`); n != 0 {
		t.Fatal("the rejected follow-up authenticated or replayed later work")
	}
}

// (D) Repeated rejected follow-ups and reconciliation for the same fenced set
// wake at most once; a changed fence set wakes once more.
func TestSnapshotFinalItemStallWakesOncePerState(t *testing.T) {
	f := newStallFixture(t, 0, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	f.fence(t, f.worker)
	f.accept(t)
	followup := f.claim(t, "po_followup")
	f.reject(t, followup, false)
	for i := 0; i < 2; i++ {
		f.reject(t, followup, true)
		f.reconcileTwiceUnchanged(t)
	}
	if a, b := f.notices(t, "backlog-fenced"), f.scopedWakes(t); a != 1 || b != 1 {
		t.Fatalf("unchanged fence set re-prompted: notices=%d wakes=%d", a, b)
	}
	// A second uncertain operation changes the fence set: one more prompt.
	f.fence(t, f.worker)
	for i := 0; i < 2; i++ {
		f.reject(t, followup, true)
		f.reconcileTwiceUnchanged(t)
	}
	if a, b := f.notices(t, "backlog-fenced"), f.scopedWakes(t); a != 2 || b != 2 {
		t.Fatalf("changed fence set: notices=%d wakes=%d, want 2 and 2", a, b)
	}
	if status := f.parentStatus(t); status != "assigned" || f.notices(t, "backlog-stall") != 0 {
		t.Fatalf("fenced parent escalated: %s", status)
	}
}

// (E) A fenced child keeps its admission: once the fence settles the
// scheduler runs it with no new owner or operator action.
func TestSnapshotFinalItemStallFencedChildRunsWhenFenceSettles(t *testing.T) {
	f := newStallFixture(t, 0, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	fence := f.fence(t, f.worker)
	f.accept(t)
	followup := f.claim(t, "po_followup")
	f.reject(t, followup, false)
	child := f.childJob(t, "INL-7002")
	if f.scopedWakes(t) != 1 || f.parentStatus(t) != "assigned" ||
		stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id=? AND status='pending'`, child) != 1 {
		t.Fatal("fenced stall did not leave one wake, an assigned parent and a pending child")
	}

	f.settle(t, fence)
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	decisions := `SELECT count(*) FROM jobs WHERE agent_id IN (?,?) AND kind<>'work' AND status IN ('pending','submitted','running')`
	if n := stallCount(t, f.s, decisions, f.po, root); n != 0 {
		t.Fatalf("settling the fence asked for %d owner decisions", n)
	}
	messages := stallCount(t, f.s, `SELECT count(*) FROM messages WHERE recipient IN (?,?) AND sender='service'`, operator, f.po)
	f.work(t, "INL-7002")
	if n := stallCount(t, f.s, `SELECT count(*) FROM messages WHERE recipient IN (?,?) AND sender='service'`, operator, f.po); n != messages {
		t.Fatalf("the settled child needed %d new service prompts", n-messages)
	}
	f.requireDelivered(t, "INL-7002")
	f.acceptAfterRejection(t, "INL-7002", followup)
}

// (F) Every child is done and the final follow-up is rejected: the
// pre-saved-backlog blocked path runs exactly once.
func TestSnapshotFinalItemStallExhaustedRejectionBlocksOnce(t *testing.T) {
	f := newStallFixture(t, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	f.accept(t)
	followup := f.claim(t, "po_followup")
	f.reject(t, followup, false)

	operatorWakes := `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND task_id=? AND instr(text,'outside role or task scope')>0`
	if status := f.parentStatus(t); status != "blocked" {
		t.Fatalf("parent %s, want blocked", status)
	}
	if a, b, c := f.notices(t, "backlog-stall"), stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "blocked:"+followup.ID),
		stallCount(t, f.s, operatorWakes, operator, f.parent); a != 1 || b != 1 || c != 1 {
		t.Fatalf("stall=%d blocked=%d operator=%d, want 1 each", a, b, c)
	}
	if n := f.rootWakes(t); n != 1 {
		t.Fatalf("root wakes = %d, want 1", n)
	}
	if n := f.notices(t, "backlog-fenced") + f.scopedWakes(t); n != 0 {
		t.Fatal("exhausted parent got a fenced wake")
	}
	f.reconcileTwiceUnchanged(t)
	// The same exhausted state never escalates twice.
	f.reject(t, followup, true)
	f.reconcileTwiceUnchanged(t)
	if a, b := f.notices(t, "backlog-stall"), stallCount(t, f.s, operatorWakes, operator, f.parent); a != 1 || b != 1 {
		t.Fatalf("repeat escalated again: stall=%d operator=%d", a, b)
	}
	if n := f.rootWakes(t); n != 1 {
		t.Fatalf("repeat woke Root again: %d", n)
	}
	if status := f.parentStatus(t); status != "assigned" {
		t.Fatalf("repeat changed the parent to %s", status)
	}
}

// rootWakes counts Root task_blocked wakes for the parent.
func (f stallFixture) rootWakes(t *testing.T) int {
	t.Helper()
	return stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN task_internal_wakes w ON w.source_id=j.source_id
		WHERE j.agent_id=? AND j.task_id=? AND j.kind='task_blocked'`, root, f.parent)
}

// (A2) As (A) without any earlier PO progress for Root: the exhausted parent
// still wakes Root exactly once, and reconciliation adds no second wake.
func TestSnapshotFinalItemStallWakesRootWithoutPriorProgress(t *testing.T) {
	f := newStallFixture(t, 0)
	defer f.s.Close()
	f.work(t, "INL-7001")
	f.accept(t)
	f.exhaust(t, runtimeapi.Result{Text: "No further action."})
	if n := stallCount(t, f.s, `SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=?`, f.parent); n != 0 {
		t.Fatal("fixture recorded PO progress for Root")
	}
	if status := f.parentStatus(t); status != "blocked" {
		t.Fatalf("parent %s, want blocked", status)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN task_internal_wakes w ON w.source_id=j.source_id
		JOIN messages m ON m.id=j.source_id AND m.sender='service' AND m.recipient=?
		WHERE j.agent_id=? AND j.task_id=? AND j.kind='task_blocked' AND j.status='pending'`, root, root, f.parent); n != 1 || f.rootWakes(t) != 1 {
		t.Fatalf("service Root wakes = %d (all %d), want exactly 1", n, f.rootWakes(t))
	}
	f.reconcileTwiceUnchanged(t)
	if n := f.rootWakes(t); n != 1 {
		t.Fatalf("root wakes after reconcile = %d, want 1", n)
	}
}
