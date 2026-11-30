package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

// outcomeCycle is the fenced parent fixture of
// TestAssessmentOutcomeStartsIndependentTrackedWork, extended through the new
// child's receipt review and the next independent parent planning wake.
type outcomeCycle struct {
	f                                                         fastHandoffE2E
	dir                                                       string
	worker, wrongWorker, oldChild, heldChild, oldJob, holdJob string
	parentWake, parentWakeSource, firstWake, firstWakeSource  string
	workStarted                                               chan string
	releaseWork                                               chan struct{}
	reviews, nextWakes                                        chan runtimeapi.Request
}

const (
	outcomeCycleReceipt = "Collected scoped prerequisite evidence for tracker:fixture new."
	outcomeCycleReport  = "Accepted the scoped prerequisite evidence receipt."
)

func newOutcomeCycle(t *testing.T) *outcomeCycle {
	return newOutcomeCycleWithReplan(t, false)
}

func newOutcomeCycleWithReplan(t *testing.T, blockedPlanRow bool) *outcomeCycle {
	t.Helper()
	f := newFastHandoffE2E(t)
	c := &outcomeCycle{f: f, dir: f.s.dir, worker: newID(), wrongWorker: newID(), oldChild: newID(), heldChild: newID(), oldJob: newID(), holdJob: newID(),
		// Each callback is expected at most once before the test consumes it;
		// a second one before then is a replay and fails without blocking.
		workStarted: make(chan string, 1), releaseWork: make(chan struct{}), reviews: make(chan runtimeapi.Request, 1), nextWakes: make(chan runtimeapi.Request, 1)}
	worker, wrongWorker, oldChild, heldChild, holdJob := c.worker, c.wrongWorker, c.oldChild, c.heldChild, c.holdJob
	err := f.s.write(func(tx *sql.Tx) error {
		var assignment string
		if e := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, f.task, f.po).Scan(&assignment); e != nil {
			return e
		}
		req := runtimeapi.Request{ID: assignment, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", InitialProjectPlan: true}
		encoded, e := json.Marshal(req)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, encoded, assignment); e != nil {
			return e
		}
		rootJob := newID()
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, 'active',?)`, f.task, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, worker, "Outcome worker"); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, wrongWorker, "Other worker"); e != nil {
			return e
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		for _, child := range []string{oldChild, heldChild} {
			if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha',?,'blocked',?)`, child, "Fixture child", f.po); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, child); e != nil {
				return e
			}
		}
		oldInput, oldReceipt := newID(), newID()
		if e = addMessage(tx, oldInput, f.po, worker, "po", "Old assigned scope", "alpha", oldChild); e != nil {
			return e
		}
		if e = addMessage(tx, oldReceipt, worker, f.po, "worker", "Old receipt", "alpha", oldChild); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", oldChild, oldReceipt, "review", "Review old receipt."); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, oldReceipt).Scan(&c.oldJob); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture uncertainty' WHERE id=?`, c.oldJob); e != nil {
			return e
		}
		source := newID()
		if e = addMessage(tx, source, "service", f.po, "system", "Old outcome", "alpha", f.task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, assignment, f.priorAssignment); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", f.task, source, "po_followup", "Original parent followup."); e != nil {
			return e
		}
		c.parentWakeSource = source
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, source).Scan(&c.parentWake); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) VALUES(?,?,?,?)`, c.oldJob, f.task, oldChild, source); e != nil {
			return e
		}
		holdSource, supervisor, investSource, assessment := newID(), newID(), newID(), newID()
		if e = addMessage(tx, holdSource, f.po, root, "po", "Hold fixture", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','completed',?,0)`, holdJob, f.po, heldChild, holdSource, []byte("{}")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, holdJob, heldChild, f.po, f.priorAssignment, holdSource); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_local_holds(job_id) VALUES(?)`, holdJob); e != nil {
			return e
		}
		if e = addMessage(tx, supervisor, root, f.po, "root", "Assess hold", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_local_supervisions(hold_job_id,source_id) VALUES(?,?)`, holdJob, supervisor); e != nil {
			return e
		}
		if e = addMessage(tx, investSource, root, f.po, "root", "Inspect exact evidence", "alpha", heldChild); e != nil {
			return e
		}
		if e = addMessage(tx, assessment, f.po, f.po, "po", "A separate prerequisite needs evidence.", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO local_hold_investigations(source_id,hold_job_id,supervisor_source_id,assessment_id) VALUES(?,?,?,?)`, investSource, holdJob, supervisor, assessment); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_hold_investigation','completed',?,0)`, newID(), f.po, heldChild, investSource, []byte("{}")); e != nil {
			return e
		}
		actions := []runtimeapi.Action{{Type: "queue_work_item", Title: "Old", PlanKey: "old", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "old", ExternalIssueRole: "implementation"}, {Type: "queue_work_item", Title: "New", PlanKey: "new", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "implementation"}}
		if blockedPlanRow {
			actions = append(actions, runtimeapi.Action{Type: "queue_work_item", Title: "Wait for input", PlanKey: "waiting", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "waiting", ExternalIssueRole: "verification", PlanBlockedReason: "Input is missing."})
		}
		for i := range actions {
			actions[i].Recipient = worker
		}
		payload, e := json.Marshal(runtimeapi.Result{Actions: actions})
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET result=? WHERE id=?`, payload, assignment); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_assignment_plans VALUES(?,?,'alpha')`, assignment, f.task); e != nil {
			return e
		}
		for idx, a := range actions {
			hash, e := planActionFingerprint(a)
			if e != nil {
				return e
			}
			status := "applied"
			if a.PlanBlockedReason != "" {
				status = "blocked"
			}
			if _, e = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason) VALUES(?,?,?,?,?,?,?)`, assignment, idx, a.PlanKey, idx, hash, status, a.PlanBlockedReason); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO project_tracked_issues VALUES('alpha',?,?)`, a.ExternalIssueSource, a.ExternalIssueID); e != nil {
				return e
			}
		}
		_, e = tx.Exec(`INSERT INTO project_tracked_issue_work VALUES('alpha','tracker:fixture','old','implementation',?)`, oldChild)
		return e
	})
	if err != nil {
		_ = f.s.Close()
		t.Fatal(err)
	}
	if err = f.s.reconcileFencedParentOutcomes(); err != nil {
		_ = f.s.Close()
		t.Fatal(err)
	}
	if err = f.s.db.QueryRow(`SELECT j.id,j.source_id FROM jobs j JOIN po_independent_outcome_wakes w ON w.source_id=j.source_id
		WHERE w.parent_task_id=? AND j.kind='po_followup' AND j.status='pending'`, f.task).Scan(&c.firstWake, &c.firstWakeSource); err != nil {
		_ = f.s.Close()
		t.Fatalf("hold assessment outcome did not create the first independent wake: %v", err)
	}
	return c
}

// outcomeCycleSend never blocks the scripted runner: a full channel means an
// unexpected extra callback, reported with t.Errorf because it runs off the
// test goroutine. runTest's stop cancels Run and waits for it to return, and
// Run drains every active job before returning, so no callback outlives the
// test function that started Run.
func outcomeCycleSend[T any](t *testing.T, ch chan<- T, v T, what, id string) {
	select {
	case ch <- v:
	default:
		t.Errorf("unexpected extra %s (replay?): %s", what, id)
	}
}

// runner drives the first independent wake to one queued scoped worker, holds
// that worker until released, accepts its exact receipt in review, and records
// the next independent wake before returning progress only.
func (c *outcomeCycle) runner(t *testing.T) runnerFuncs {
	return fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		start := func() error {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return err
			}
			runtimeapi.NotifyStart(ctx)
			return nil
		}
		switch {
		case req.IndependentParentOutcome && req.ID == c.firstWake:
			if err := start(); err != nil {
				return runtimeapi.Result{}, err
			}
			proposal := func(id, role string) runtimeapi.Action {
				return runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Scoped prerequisite", Body: "Produce scoped evidence.", Recipient: c.worker, ExternalIssueSource: "tracker:fixture", ExternalIssueID: id, ExternalIssueRole: role}
			}
			wrong := proposal("new", "other")
			wrong.Recipient = c.wrongWorker
			return runtimeapi.Result{Actions: []runtimeapi.Action{proposal("old", "followup"), proposal("foreign", "implementation"), wrong, proposal("new", "evidence"), {Type: "report_progress", Project: "alpha", Body: "Continue independent evidence."}}}, nil
		case req.IndependentParentOutcome:
			if err := start(); err != nil {
				return runtimeapi.Result{}, err
			}
			outcomeCycleSend(t, c.nextWakes, req, "independent parent wake", req.ID)
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "Accepted prerequisite evidence recorded; the fenced child remains unresolved."}}}, nil
		case req.Kind == "work":
			if err := start(); err != nil {
				return runtimeapi.Result{}, err
			}
			outcomeCycleSend(t, c.workStarted, req.ID, "worker start", req.ID)
			select {
			case <-c.releaseWork:
			case <-ctx.Done():
				return runtimeapi.Result{}, ctx.Err()
			}
			return runtimeapi.Result{Text: outcomeCycleReceipt}, nil
		case req.Kind == "review":
			if err := start(); err != nil {
				return runtimeapi.Result{}, err
			}
			outcomeCycleSend(t, c.reviews, req, "receipt review", req.ID)
			var sender string
			for _, m := range req.Context {
				if m.Role == "worker" {
					sender = m.Sender
				}
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: sender}, {Type: "report", Body: outcomeCycleReport}}}, nil
		}
		return runtimeapi.Result{Text: "Fixture complete"}, nil
	})
}

func outcomeCycleWait[T any](t *testing.T, s *Service, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(12 * time.Second):
		outcomeCycleDump(t, s)
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func outcomeCycleDump(t *testing.T, s *Service) {
	t.Helper()
	rows, err := s.db.Query(`SELECT kind,status,COALESCE(task_id,''),COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var kind, status, task, diagnostic string
		if rows.Scan(&kind, &status, &task, &diagnostic) == nil {
			t.Log(kind, status, task, diagnostic)
		}
	}
	var events, undelivered, wakes int
	_ = s.db.QueryRow(`SELECT (SELECT count(*) FROM po_parent_outcome_events),(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id IS NULL),(SELECT count(*) FROM po_independent_outcome_wakes)`).Scan(&events, &undelivered, &wakes)
	t.Logf("events=%d undelivered=%d wakes=%d", events, undelivered, wakes)
}

// newChild returns the single child admitted by the first independent wake.
func (c *outcomeCycle) newChild(t *testing.T) string {
	t.Helper()
	var child string
	if err := c.f.s.db.QueryRow(`SELECT child_task_id FROM project_tracked_issue_work WHERE project_id='alpha' AND source='tracker:fixture' AND issue_id='new' AND work_role='evidence'`).Scan(&child); err != nil {
		t.Fatalf("scoped child unavailable: %v", err)
	}
	return child
}

type outcomeCycleCounts struct {
	wakes, wakeJobs, events, undelivered, work, reviews, followups, rootJobs int
}

// outcomeCycleRootJobs is the fixture's completed Root operator_message job.
// PO progress notes reach Root as messages and never start a Root job here.
const outcomeCycleRootJobs = 1

// outcomeCycleDelivered is the settled cycle: the first and next independent
// wakes with one job each; fenced, hold-assessment and accepted-review events,
// all delivered; one worker and one review on the new child; the fenced parent
// follow-up plus both wakes; and only the fixture Root job.
var outcomeCycleDelivered = outcomeCycleCounts{wakes: 2, wakeJobs: 2, events: 3, undelivered: 0, work: 1, reviews: 1, followups: 3, rootJobs: outcomeCycleRootJobs}

// outcomeCycleLost is the state after the accepted review committed but its
// next wake was lost: the review event is recorded and undelivered.
var outcomeCycleLost = outcomeCycleCounts{wakes: 1, wakeJobs: 1, events: 3, undelivered: 1, work: 1, reviews: 1, followups: 2, rootJobs: outcomeCycleRootJobs}

func (c *outcomeCycle) counts(t *testing.T, child string) outcomeCycleCounts {
	t.Helper()
	var n outcomeCycleCounts
	if err := c.f.s.db.QueryRow(`SELECT
		(SELECT count(*) FROM po_independent_outcome_wakes WHERE parent_task_id=?),
		(SELECT count(*) FROM jobs j JOIN po_independent_outcome_wakes w ON w.source_id=j.source_id WHERE w.parent_task_id=?),
		(SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=?),
		(SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL),
		(SELECT count(*) FROM jobs WHERE kind='work'),
		(SELECT count(*) FROM jobs WHERE kind='review' AND task_id=?),
		(SELECT count(*) FROM jobs WHERE kind='po_followup' AND task_id=?),
		(SELECT count(*) FROM jobs WHERE agent_id='root')`, c.f.task, c.f.task, c.f.task, c.f.task, child, c.f.task).
		Scan(&n.wakes, &n.wakeJobs, &n.events, &n.undelivered, &n.work, &n.reviews, &n.followups, &n.rootJobs); err != nil {
		t.Fatal(err)
	}
	return n
}

// acceptedReview asserts that the worker receipt reached the PO as exactly one
// review of that receipt and returns the review job ID.
func (c *outcomeCycle) acceptedReview(t *testing.T, child string, req runtimeapi.Request) string {
	t.Helper()
	if req.Kind != "review" || req.AgentID != c.f.po || req.Role != "po" || req.ProjectID != "alpha" || req.TaskID != child {
		t.Fatalf("receipt review scope = %+v", req)
	}
	var review, source, sender, recipient, role, text string
	var reviews int
	if err := c.f.s.db.QueryRow(`SELECT count(*),min(j.id),min(j.source_id),min(m.sender),min(m.recipient),min(m.role),min(m.text) FROM jobs j JOIN messages m ON m.id=j.source_id
		WHERE j.kind='review' AND j.task_id=? AND j.agent_id=? AND j.project_id='alpha'`, child, c.f.po).Scan(&reviews, &review, &source, &sender, &recipient, &role, &text); err != nil {
		t.Fatal(err)
	}
	if reviews != 1 || review != req.ID || sender != c.worker || recipient != c.f.po || role != "worker" || text != outcomeCycleReceipt {
		t.Fatalf("receipt review = %d %s source=%s %s->%s %s %q", reviews, review, source, sender, recipient, role, text)
	}
	if !req.IndependentReviewIsolation {
		t.Error("receipt review beside the uncertain PO job was not isolated")
	}
	return review
}

// nextWake asserts exactly one further parent planning wake, delivered from
// exactly the accepted child review, and returns its source and job.
func (c *outcomeCycle) nextWake(t *testing.T, child, review string) (source, wake string) {
	t.Helper()
	sources, err := querySlice(c.f.s.db, `SELECT source_id FROM po_independent_outcome_wakes WHERE parent_task_id=? AND source_id<>? ORDER BY rowid`, func(rows *sql.Rows) (string, error) {
		var id string
		err := rows.Scan(&id)
		return id, err
	}, c.f.task, c.firstWakeSource)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		outcomeCycleDump(t, c.f.s)
		t.Fatalf("next independent parent wakes = %d, want 1", len(sources))
	}
	source = sources[0]
	var assignment, fenced, uncertain, revision string
	if err = c.f.s.db.QueryRow(`SELECT assignment_id,fenced_job_id,uncertain_job_id,goal_revision FROM po_independent_outcome_wakes WHERE source_id=?`, source).Scan(&assignment, &fenced, &uncertain, &revision); err != nil {
		t.Fatal(err)
	}
	if assignment != c.f.priorAssignment || fenced != c.parentWake || uncertain != c.oldJob || revision != c.f.revision {
		t.Fatalf("next wake scope = assignment %s fenced %s uncertain %s revision %s", assignment, fenced, uncertain, revision)
	}
	var jobs int
	var agent, project, task, kind string
	if err = c.f.s.db.QueryRow(`SELECT count(*),min(id),min(agent_id),min(project_id),min(task_id),min(kind) FROM jobs WHERE source_id=?`, source).Scan(&jobs, &wake, &agent, &project, &task, &kind); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 || agent != c.f.po || project != "alpha" || task != c.f.task || kind != "po_followup" {
		t.Fatalf("next wake job = %d %s %s %s %s", jobs, agent, project, task, kind)
	}
	var sender, recipient, role, text, msgTask string
	if err = c.f.s.db.QueryRow(`SELECT sender,recipient,role,text,task_id FROM messages WHERE id=?`, source).Scan(&sender, &recipient, &role, &text, &msgTask); err != nil {
		t.Fatal(err)
	}
	if sender != "service" || recipient != c.f.po || role != "system" || msgTask != c.f.task {
		t.Fatalf("next wake message = %s->%s %s task %s", sender, recipient, role, msgTask)
	}
	for _, want := range []string{"Scoped prerequisite [completed]: " + outcomeCycleReport, "remain fenced"} {
		if !strings.Contains(text, want) {
			t.Fatalf("next wake summary lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Fixture child") {
		t.Fatalf("next wake repeats fenced or already delivered children:\n%s", text)
	}
	type event struct{ job, child, delivered string }
	events, err := querySlice(c.f.s.db, `SELECT job_id,child_task_id,COALESCE(delivered_source_id,'') FROM po_parent_outcome_events WHERE parent_task_id=? ORDER BY rowid`, func(rows *sql.Rows) (event, error) {
		var e event
		err := rows.Scan(&e.job, &e.child, &e.delivered)
		return e, err
	}, c.f.task)
	if err != nil {
		t.Fatal(err)
	}
	delivered := 0
	for _, e := range events {
		switch {
		case e.delivered == "":
			t.Errorf("undelivered event %s for child %s", e.job, e.child)
		case e.child == child:
			if e.job != review || e.delivered != source {
				t.Errorf("accepted child event %s delivered to %s, want review %s delivered to %s", e.job, e.delivered, review, source)
			}
			delivered++
		case e.delivered == source:
			t.Errorf("unrelated event %s for child %s delivered to the next wake", e.job, e.child)
		case e.job == c.oldJob && e.delivered != c.parentWakeSource:
			t.Errorf("fenced event moved to %s", e.delivered)
		case e.child == c.heldChild && e.delivered != c.firstWakeSource:
			t.Errorf("hold assessment event moved to %s", e.delivered)
		}
	}
	if delivered != 1 {
		t.Fatalf("accepted child events = %d, want 1", delivered)
	}
	return source, wake
}

// fenceIntact asserts the original uncertain review, its fenced parent
// follow-up, and the hold are untouched by the cycle.
func (c *outcomeCycle) fenceIntact(t *testing.T) {
	t.Helper()
	var oldState, holdState, wakeState string
	if err := c.f.s.db.QueryRow(`SELECT (SELECT status FROM jobs WHERE id=?),(SELECT status FROM task_holds WHERE job_id=?),(SELECT status FROM jobs WHERE id=?)`, c.oldJob, c.holdJob, c.parentWake).Scan(&oldState, &holdState, &wakeState); err != nil {
		t.Fatal(err)
	}
	if oldState != "uncertain" || holdState != "active" || wakeState != "pending" {
		t.Fatalf("fence changed: old=%s hold=%s parent=%s", oldState, holdState, wakeState)
	}
}

// noFurtherCallbacks asserts the runtime made no wake, worker or review
// callback beyond those the test already consumed.
func (c *outcomeCycle) noFurtherCallbacks(t *testing.T) {
	t.Helper()
	select {
	case req := <-c.nextWakes:
		t.Errorf("runtime replayed independent wake %s", req.ID)
	default:
	}
	select {
	case req := <-c.reviews:
		t.Errorf("runtime replayed review %s", req.ID)
	default:
	}
	select {
	case id := <-c.workStarted:
		t.Errorf("runtime replayed worker %s", id)
	default:
	}
}

func (c *outcomeCycle) reopen(t *testing.T) {
	t.Helper()
	s, err := Open(Options{Directory: c.dir, Poll: 15 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	// A later runTest stop closes it first; this covers early failures.
	t.Cleanup(func() { _ = s.Close() })
	c.f.s = s
}

func (c *outcomeCycle) reconcileAll(t *testing.T) {
	t.Helper()
	if err := c.f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	if err := c.f.s.write(func(tx *sql.Tx) error { return c.f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
}

func TestIndependentParentOutcomeCycleThroughNextPlanningWake(t *testing.T) {
	t.Run("accepted receipt wakes parent once and survives restart", func(t *testing.T) {
		c := newOutcomeCycle(t)
		stop := runTest(t, c.f.s, c.runner(t))
		defer stop()
		outcomeCycleWait(t, c.f.s, c.workStarted, "independent worker start")
		child := c.newChild(t)
		close(c.releaseWork)
		review := c.acceptedReview(t, child, outcomeCycleWait(t, c.f.s, c.reviews, "receipt review"))
		next := outcomeCycleWait(t, c.f.s, c.nextWakes, "next independent parent wake")
		source, wake := c.nextWake(t, child, review)
		if next.ID != wake || next.TaskID != c.f.task || next.Kind != "po_followup" || len(next.Context) != 2 || next.Context[1].ID != source || next.Context[0].ID != c.f.priorAssignment {
			t.Fatalf("next wake request = %s task %s kind %s context %+v", next.ID, next.TaskID, next.Kind, next.Context)
		}
		if !strings.Contains(next.Context[1].Text, outcomeCycleReport) {
			t.Fatalf("next wake context lacks the accepted outcome: %q", next.Context[1].Text)
		}
		waitProjectPlanCount(t, c.f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, wake)
		var childStatus string
		if err := c.f.s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, child).Scan(&childStatus); err != nil || childStatus != "completed" {
			t.Fatalf("accepted child status = %s, %v", childStatus, err)
		}
		c.fenceIntact(t)
		waitProjectPlanCount(t, c.f.s, 0, `SELECT count(*) FROM jobs WHERE status IN ('submitted','running')`)
		if got := c.counts(t, child); got != outcomeCycleDelivered {
			t.Fatalf("cycle counts = %+v, want %+v", got, outcomeCycleDelivered)
		}

		t.Run("reconcile and restart are idempotent", func(t *testing.T) {
			c.reconcileAll(t)
			if got := c.counts(t, child); got != outcomeCycleDelivered {
				t.Fatalf("in-process reconcile counts = %+v, want %+v", got, outcomeCycleDelivered)
			}
			stop()
			c.reopen(t)
			c.reconcileAll(t)
			c.reconcileAll(t)
			if got := c.counts(t, child); got != outcomeCycleDelivered {
				t.Fatalf("restart reconcile counts = %+v, want %+v", got, outcomeCycleDelivered)
			}
			if again, _ := c.nextWake(t, child, review); again != source {
				t.Fatalf("restart replaced wake %s with %s", source, again)
			}
			// The runtime's own startup reconcile and claim loop must not
			// replay the wake, worker or review either.
			restarted := runTest(t, c.f.s, c.runner(t))
			defer restarted()
			time.Sleep(500 * time.Millisecond)
			waitProjectPlanCount(t, c.f.s, 0, `SELECT count(*) FROM jobs WHERE status IN ('submitted','running')`)
			if got := c.counts(t, child); got != outcomeCycleDelivered {
				t.Fatalf("restarted runtime counts = %+v, want %+v", got, outcomeCycleDelivered)
			}
			c.noFurtherCallbacks(t)
			c.fenceIntact(t)
		})
	})

	t.Run("restart before wake delivers recorded outcome once", func(t *testing.T) {
		c := newOutcomeCycle(t)
		stop := runTest(t, c.f.s, c.runner(t))
		defer stop()
		outcomeCycleWait(t, c.f.s, c.workStarted, "independent worker start")
		child := c.newChild(t)
		// Simulate the post-commit reconcile savepoint failing (as on a crash
		// between accepting the receipt and creating the wake): the review
		// commits, its outcome event stays recorded and undelivered.
		if _, err := c.f.s.db.Exec(`CREATE TRIGGER test_outcome_wake_lost BEFORE INSERT ON po_independent_outcome_wakes BEGIN SELECT RAISE(ABORT,'simulated loss before parent outcome wake'); END`); err != nil {
			t.Fatal(err)
		}
		close(c.releaseWork)
		review := c.acceptedReview(t, child, outcomeCycleWait(t, c.f.s, c.reviews, "receipt review"))
		waitProjectPlanCount(t, c.f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, review)
		waitProjectPlanCount(t, c.f.s, 0, `SELECT count(*) FROM jobs WHERE status IN ('submitted','running')`)
		var events, undelivered int
		if err := c.f.s.db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE delivered_source_id IS NULL) FROM po_parent_outcome_events WHERE child_task_id=? AND job_id=?`, child, review).Scan(&events, &undelivered); err != nil {
			t.Fatal(err)
		}
		if events != 1 || undelivered != 1 {
			t.Fatalf("recorded outcome before restart: events=%d undelivered=%d", events, undelivered)
		}
		if got := c.counts(t, child); got != outcomeCycleLost {
			t.Fatalf("counts after simulated loss = %+v, want %+v", got, outcomeCycleLost)
		}
		stop()
		c.reopen(t)
		if _, err := c.f.s.db.Exec(`DROP TRIGGER test_outcome_wake_lost`); err != nil {
			t.Fatal(err)
		}
		// The startup reconcile alone must rediscover the undelivered event.
		if err := c.f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
		source, wake := c.nextWake(t, child, review)
		if got := c.counts(t, child); got != outcomeCycleDelivered {
			t.Fatalf("startup recovery counts = %+v, want %+v", got, outcomeCycleDelivered)
		}
		c.reconcileAll(t)
		c.reconcileAll(t)
		if got := c.counts(t, child); got != outcomeCycleDelivered {
			t.Fatalf("repeated reconcile counts = %+v, want %+v", got, outcomeCycleDelivered)
		}
		var status string
		if err := c.f.s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, wake).Scan(&status); err != nil || status != "pending" {
			t.Fatalf("recovered wake status = %s, %v", status, err)
		}
		// The recovered wake is still authoritative when the runtime runs it.
		restarted := runTest(t, c.f.s, c.runner(t))
		defer restarted()
		next := outcomeCycleWait(t, c.f.s, c.nextWakes, "recovered independent parent wake")
		if next.ID != wake || len(next.Context) != 2 || next.Context[1].ID != source {
			t.Fatalf("recovered wake request = %s context %+v", next.ID, next.Context)
		}
		waitProjectPlanCount(t, c.f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, wake)
		waitProjectPlanCount(t, c.f.s, 0, `SELECT count(*) FROM jobs WHERE status IN ('submitted','running')`)
		if got := c.counts(t, child); got != outcomeCycleDelivered {
			t.Fatalf("recovered cycle counts = %+v, want %+v", got, outcomeCycleDelivered)
		}
		c.noFurtherCallbacks(t)
		c.fenceIntact(t)
	})
}
