//go:build darwin || linux

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// invalidWakeDecision drives a saved-backlog parent through the real planner,
// an accepted child, a follow-up that requests an approval and the operator's
// decision, then claims the PO's decision turn.
func invalidWakeDecision(t *testing.T) (stallFixture, job) {
	t.Helper()
	f := newStallFixture(t, 0)
	f.work(t, "INL-7001")
	f.accept(t)
	requester := f.claim(t, "po_followup")
	completeBacklogStep(t, f.s, requester, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "request_approval", Project: "alpha", Title: "Decide the victory rule", Body: "Choose option A or B.",
	}}})
	var approval string
	if err := f.s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND status='pending'`, f.parent).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"approved","note":"B"}`))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", approval)
	w := httptest.NewRecorder()
	f.s.decideApproval(w, r)
	if w.Code != 200 {
		t.Fatalf("decision=%d %s", w.Code, w.Body.String())
	}
	decided := f.claim(t, "approval_approved")
	// Rebind the requesting follow-up to another assignment so the turn is
	// rejected with or without an approval-lineage follow-up fallback.
	if _, err := f.s.db.Exec(`UPDATE po_followups SET assignment_id=? WHERE source_id=?`, decided.Source, requester.Source); err != nil {
		t.Fatal(err)
	}
	return f, decided
}

func invalidWakeRunNative(t *testing.T, f stallFixture, j job, result runtimeapi.Result) {
	t.Helper()
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	output := filepath.Join(dir, "result.json")
	if err = os.WriteFile(output, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err = f.s.runJob(context.Background(), nativeFixtureRunner(t, filepath.Join(dir, "native"), output), j); err != nil {
		t.Fatal(err)
	}
}

var invalidWakeQueued = runtimeapi.Result{Text: "Queued the approved rule.", Actions: []runtimeapi.Action{
	{Type: "queue_work_item", Recipient: "", Title: "Apply the approved rule", Body: "Implement option B."},
	{Type: "report_progress", Recipient: "root", Body: "The operator chose option B; the rule is queued."},
}, Attachments: []runtimeapi.Attachment{}}

type invalidWakeLedger struct{ rootWakes, rootJobs, keys, plain, notices, raw, queued, messages, jobs int }

// The exact operator sentences, spelled out so the wording cannot drift.
const (
	invalidWakeWoken     = "Root has been asked to follow up."
	invalidWakePending   = "Root already has a pending follow-up for this task."
	invalidWakeRootHold  = "The task is on a hold owned by Root, which decides the next step; no new follow-up was scheduled."
	invalidWakeTechHold  = "The task is on a technical hold that stays with the project owner, who decides the next step once the blocker is resolved; no new follow-up was scheduled."
	invalidWakeLocalHold = "The task is on a local hold that stays with the project owner, who decides the next step; no new follow-up was scheduled."
	invalidWakeOtherHold = "The task is on a hold that awaits your or Root's decision; no new follow-up was scheduled."
)

func (f stallFixture) invalidWakeNotice(t *testing.T, tail string) string {
	t.Helper()
	var title string
	if err := f.s.db.QueryRow(`SELECT title FROM tasks WHERE id=?`, f.parent).Scan(&title); err != nil {
		t.Fatal(err)
	}
	return "The project owner's decision for “" + title + "” could not be applied: Agent Chat rejected it and applied none of its proposed workflow actions. " + tail
}

func requireInvalidWakeInRoot(t *testing.T, s *Service, id, text string) {
	t.Helper()
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range state.Messages {
		if message.ID == id && message.Text == text && message.RoomID == directRoom(root, operator) &&
			message.Sender == "service" && message.Recipient == operator && message.Role == "system" {
			return
		}
	}
	t.Fatal("keyed app notice missing from the operator's Root transcript")
}

func (f stallFixture) invalidWakeLedger(t *testing.T, id, tail string) invalidWakeLedger {
	t.Helper()
	return invalidWakeLedger{
		rootWakes: stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN task_internal_wakes w ON w.source_id=j.source_id
			WHERE j.agent_id=? AND j.task_id=? AND j.kind='task_blocked'`, root, f.parent),
		rootJobs: stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE agent_id=? AND task_id=?`, root, f.parent),
		keys:     stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "invalid-result-root:"+id),
		plain: stallCount(t, f.s, `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND task_id=? AND text=?`,
			operator, f.parent, f.invalidWakeNotice(t, tail)),
		notices: stallCount(t, f.s, `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND task_id=?
			AND text LIKE 'The project owner''s decision for %'`, operator, f.parent),
		raw:      stallCount(t, f.s, `SELECT count(*) FROM messages WHERE recipient=? AND instr(text,'invalid runtime result')>0`, operator),
		queued:   stallCount(t, f.s, `SELECT count(*) FROM tasks WHERE title='Apply the approved rule'`),
		messages: stallCount(t, f.s, `SELECT count(*) FROM messages`),
		jobs:     stallCount(t, f.s, `SELECT count(*) FROM jobs`),
	}
}

// (a)+(b) The #167 shape: an approval turn on a saved-backlog parent is
// rejected before apply. Root is woken exactly once and the operator gets one
// plain message; reconciling and a repeated completion add nothing and no
// rejected action is replayed.
func TestInvalidParentResultWakesRootOnce(t *testing.T) {
	f, decided := invalidWakeDecision(t)
	defer f.s.Close()
	queued := invalidWakeQueued
	queued.Actions = append([]runtimeapi.Action(nil), queued.Actions...)
	queued.Actions[0].Recipient = f.worker
	invalidWakeRunNative(t, f, decided, queued)
	var diagnostic string
	if err := f.s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, decided.ID).Scan(&diagnostic); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(diagnostic, "invalid runtime result: ") || f.parentStatus(t) != "blocked" {
		t.Fatalf("decision turn diagnostic=%q parent=%s, want a blocked rejection", diagnostic, f.parentStatus(t))
	}
	want := invalidWakeLedger{rootWakes: 1, keys: 1, plain: 1}
	got := f.invalidWakeLedger(t, decided.ID, invalidWakeWoken)
	if got.rootWakes != want.rootWakes || got.keys != want.keys || got.plain != want.plain || got.raw != 0 || got.queued != 0 {
		t.Fatalf("rejection visibility %+v, want one Root wake, one key, one plain message, no raw text and no replay", got)
	}
	var notice string
	if err := f.s.db.QueryRow("SELECT message_id FROM workflow_notices WHERE event_key=?", invalidResultRootPrefix+decided.ID).Scan(&notice); err != nil {
		t.Fatal(err)
	}
	requireInvalidWakeInRoot(t, f.s, notice, f.invalidWakeNotice(t, invalidWakeWoken))
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.agent_id=? AND j.task_id=?
		AND j.kind='task_blocked' AND j.status='pending' AND m.sender='service' AND m.recipient=? AND instr(m.text,?)>0 AND instr(m.text,?)>0`,
		root, f.parent, root, decided.ID, diagnostic); n != 1 {
		t.Fatal("the Root wake does not carry the rejected job and its diagnostic")
	}
	f.reconcileTwiceUnchanged(t)
	if _, err := f.s.db.Exec(`UPDATE jobs SET status='running',diagnostic=NULL,result=NULL WHERE id=?`, decided.ID); err != nil {
		t.Fatal(err)
	}
	completeBacklogStep(t, f.s, decided, queued)
	again := f.invalidWakeLedger(t, decided.ID, invalidWakeWoken)
	if again.rootWakes != 1 || again.keys != 1 || again.plain != 1 || again.raw != 0 || again.queued != 0 {
		t.Fatalf("repeated completion changed visibility: %+v", again)
	}
	f.reconcileTwiceUnchanged(t)
}

// A worker's invalid result keeps its existing path.
func TestInvalidWorkerResultKeepsExistingPath(t *testing.T) {
	f := newStallFixture(t, 0)
	defer f.s.Close()
	work := f.claim(t, "work")
	before := f.ledger(t).rootWakes
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Title: "Not a worker action", Body: "Rejected."}}})
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE 'invalid runtime result: %'`, work.ID); n != 1 {
		t.Fatal("the worker result was not rejected")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM messages m JOIN jobs j ON j.id=? AND m.text=j.diagnostic WHERE m.sender='service' AND m.recipient=?`, work.ID, operator); n != 1 {
		t.Fatal("the worker rejection lost its existing operator message")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "invalid-result-root:"+work.ID); n != 0 || f.ledger(t).rootWakes != before {
		t.Fatal("a worker rejection used the parent wake")
	}
}

// (c) The legacy rejected snapshot follow-up shape that recoverBacklogFollowup
// repairs is never given the new wake, so recovery still fires.
func TestInvalidParentWakeLeavesBacklogRecovery(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-9001", "INL-9002"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": "Fixture", "status": "Backlog", "state_type": "unstarted", "description": "Scoped"} {
			form.Add(k, v)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body.String())
	}
	var parent, first string
	failed, failedSource, accepted, receipt := newID(), newID(), newID(), newID()
	const evidence = "Accepted register remains incomplete by scope."
	if err := f.s.write(func(tx *sql.Tx) error {
		var assignment, plan string
		if err := tx.QueryRow(`SELECT b.parent_id,b.assignment_id,j.id FROM backlog_snapshots b JOIN backlog_plan_turns turn ON turn.snapshot_id=b.id JOIN jobs j ON j.source_id=turn.source_id WHERE b.id=?`, snapshot).Scan(&parent, &assignment, &plan); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',result='{}' WHERE id=?`, plan); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE backlog_snapshot_issues SET disposition='ready',worker_id=?,work_title=issue_id,brief='Authorized fixture scope.' WHERE snapshot_id=?`, f.worker, snapshot); err != nil {
			return err
		}
		if err := f.s.admitBacklogReady(tx, snapshot); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9001'`, snapshot).Scan(&first); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed' WHERE task_id=? AND kind='work'`, first); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='completed',owner_id=? WHERE id=?`, f.po, first); err != nil {
			return err
		}
		if err := addMessage(tx, receipt, f.worker, f.po, "worker", evidence, "alpha", first); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'review','completed','{}','{}',0)`, accepted, f.po, first, receipt); err != nil {
			return err
		}
		report := newID()
		if err := addMessage(tx, report, f.po, f.po, "po", evidence, "alpha", first); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO accepted_task_reports(task_id,message_id,job_id) VALUES(?,?,?)`, first, report, accepted); err != nil {
			return err
		}
		if err := addMessage(tx, failedSource, "service", f.po, "system", "Work item outcomes:", "alpha", parent); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) VALUES(?,?,?,?)`, accepted, parent, first, failedSource); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, failedSource, plan, assignment); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,diagnostic,next_at)
		  VALUES(?,?,'alpha',?,?,'po_followup','completed','{"role":"po"}','{"text":"Unapplied."}',?,0)`, failed, f.po, parent, failedSource, rejectedBacklogFollowup); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO job_timing(job_id,enqueued_at,settled_at) VALUES(?,1,4)`, failed); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome) VALUES(?,1,1,2,3,4,'completed')`, failed); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, parent); err != nil {
			return err
		}
		if err := workflowNotice(tx, "alpha", "blocked:"+failed, "A task could not continue."); err != nil {
			return err
		}
		// The rejection path offers this job to the new wake; it must decline.
		visible, err := f.s.wakeRootForInvalidParentResult(tx, job{ID: failed, Agent: f.po, Project: "alpha", Task: parent, Source: failedSource,
			Kind: "po_followup", Request: runtimeapi.Request{Role: "po"}}, rejectedBacklogFollowup)
		if err != nil || visible {
			t.Errorf("legacy snapshot follow-up took the parent wake: %v", err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE task_id=? AND agent_id=?`, parent, root); n != 0 {
		t.Fatalf("Root jobs on the parent = %d, want 0", n)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_followup_recoveries WHERE failed_job_id=?`, failed)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
}

// (d) An uncertain PO parent turn keeps its uncertain disposition and gets
// neither the plain message nor the new wake.
func TestInvalidParentWakeLeavesUncertainDisposition(t *testing.T) {
	f, decided := invalidWakeDecision(t)
	defer f.s.Close()
	if err := f.s.disposition(decided.ID, "uncertain", "native outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := f.s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, decided.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	got := f.invalidWakeLedger(t, decided.ID, invalidWakeWoken)
	if status != "uncertain" || got.keys != 0 || got.plain != 0 || got.rootWakes != 0 {
		t.Fatalf("uncertain turn status=%s visibility=%+v", status, got)
	}
}

// A taskless Root turn on an operator message that is rejected before apply
// gives the operator exactly one plain terminal message and never wakes Root.
func TestInvalidRootOperatorResultExplainsOnce(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	if status := postBacklogIntake(s, newID(), "Show the option B concept."); status != http.StatusCreated {
		t.Fatalf("operator ingress returned %d", status)
	}
	turn, err := s.claim(nil)
	if err != nil || turn == nil || turn.Kind != "operator_message" || turn.Agent != root {
		t.Fatalf("claim Root turn: %+v %v", turn, err)
	}
	result := runtimeapi.Result{Text: "Here is option B.", Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{{Path: "../Grasper-option-B.png", Name: "Grasper-option-B.png", MediaType: "image/png"}}}
	runner := fastHandoffTestRunner(func(context.Context, runtimeapi.Request) (runtimeapi.Result, error) { return result, nil })
	if err = s.runJob(context.Background(), runner, *turn); err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const plain = "Root could not complete your request because a file it tried to attach was outside its workspace. Agent Chat did not carry out the proposed actions. No follow-up is scheduled. If you still need help, send a new request."
	check := func(stage string) {
		t.Helper()
		if n := count(`SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE 'invalid runtime result: attachment %'`, turn.ID); n != 1 {
			t.Fatalf("%s: the Root turn was not rejected for its attachment", stage)
		}
		if n := count(`SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND text=?`, operator, plain); n != 1 {
			t.Fatalf("%s: plain operator messages = %d, want 1", stage, n)
		}
		var notice string
		if err := s.db.QueryRow(`SELECT id FROM messages WHERE sender='service' AND recipient=? AND text=?`, operator, plain).Scan(&notice); err != nil {
			t.Fatal(err)
		}
		requireInvalidWakeInRoot(t, s, notice, plain)
		if n := count(`SELECT count(*) FROM messages WHERE recipient=? AND (instr(text,'invalid runtime result')>0 OR instr(text,'Grasper')>0)`, operator); n != 0 {
			t.Fatalf("%s: the operator received the raw diagnostic", stage)
		}
		if n := count(`SELECT count(*) FROM jobs WHERE agent_id=? AND id<>?`, root, turn.ID); n != 0 {
			t.Fatalf("%s: Root jobs after its own rejection = %d, want 0", stage, n)
		}
	}
	check("first")
	if _, err = s.db.Exec(`UPDATE jobs SET status='running',diagnostic=NULL,result=NULL WHERE id=?`, turn.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.complete(*turn, result, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	check("repeated")
}

// rejectWithQueuedWork runs the claimed decision turn so it is rejected.
func (f stallFixture) rejectWithQueuedWork(t *testing.T, decided job) {
	t.Helper()
	queued := invalidWakeQueued
	queued.Actions = append([]runtimeapi.Action(nil), queued.Actions...)
	queued.Actions[0].Recipient = f.worker
	invalidWakeRunNative(t, f, decided, queued)
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE 'invalid runtime result: %'`, decided.ID); n != 1 || f.parentStatus(t) != "blocked" {
		t.Fatal("the decision turn was not rejected")
	}
}

// (b) Root already has a live follow-up for the task: the operator is told
// so and no second Root job is created.
func TestInvalidParentResultNamesExistingRootFollowup(t *testing.T) {
	f, decided := invalidWakeDecision(t)
	defer f.s.Close()
	source, existing := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, source, "service", root, "system", "An earlier blocker on this task.", "alpha", f.parent); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'task_blocked','pending','{}',?)`,
			existing, root, f.parent, source, now()+3600_000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.rejectWithQueuedWork(t, decided)
	got := f.invalidWakeLedger(t, decided.ID, invalidWakePending)
	if got.plain != 1 || got.notices != 1 || got.keys != 1 || got.rootJobs != 1 || got.raw != 0 || got.queued != 0 {
		t.Fatalf("existing Root follow-up visibility %+v, want one exact notice and only the existing Root job", got)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id=? AND status='pending'`, existing); n != 1 {
		t.Fatal("the existing Root follow-up changed")
	}
	f.reconcileTwiceUnchanged(t)
}

// (c) An active hold suppresses the wake: the operator is told whose hold
// decides next, and no Root job is created.
func TestInvalidParentResultNamesActiveHold(t *testing.T) {
	for name, c := range map[string]struct {
		tables []string
		tail   string
	}{
		"root owned": {[]string{"root_owned_holds"}, invalidWakeRootHold},
		"technical":  {[]string{"task_local_holds", "po_technical_holds"}, invalidWakeTechHold},
		"local":      {[]string{"task_local_holds"}, invalidWakeLocalHold},
		"escalated":  {nil, invalidWakeOtherHold},
	} {
		t.Run(name, func(t *testing.T) {
			f, decided := invalidWakeDecision(t)
			defer f.s.Close()
			if err := f.s.write(func(tx *sql.Tx) error {
				var held, assignment string
				if err := tx.QueryRow(`SELECT j.id,b.assignment_id FROM jobs j JOIN backlog_snapshots b ON b.parent_id=j.task_id
					WHERE j.task_id=? AND j.kind='po_followup' AND j.status='completed' ORDER BY j.rowid DESC LIMIT 1`, f.parent).Scan(&held, &assignment); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`,
					held, f.parent, f.po, assignment, assignment); err != nil {
					return err
				}
				for _, table := range c.tables {
					if _, err := tx.Exec(`INSERT INTO `+table+`(job_id) VALUES(?)`, held); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.rejectWithQueuedWork(t, decided)
			got := f.invalidWakeLedger(t, decided.ID, c.tail)
			if got.plain != 1 || got.notices != 1 || got.keys != 1 || got.rootJobs != 0 || got.raw != 0 || got.queued != 0 {
				t.Fatalf("held task visibility %+v, want one exact notice and no Root job", got)
			}
			var notice string
			if err := f.s.db.QueryRow("SELECT message_id FROM workflow_notices WHERE event_key=?", invalidResultRootPrefix+decided.ID).Scan(&notice); err != nil {
				t.Fatal(err)
			}
			requireInvalidWakeInRoot(t, f.s, notice, f.invalidWakeNotice(t, c.tail))
		})
	}
}
