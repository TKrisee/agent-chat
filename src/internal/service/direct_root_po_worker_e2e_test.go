package service

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryMultilineRootAssignmentStartsWorker(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	second := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO agents VALUES(?,'Other worker','worker','alpha','model','medium')`, second)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var starts, scopeCalls atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "New authorized fixture", Body: "Deliver both approved fixture outcomes with evidence."}}}, nil
		case "assignment":
			if req.AgentID != f.po || !req.DirectRootParentAssignment {
				return runtimeapi.Result{}, fmt.Errorf("wrong appointed PO or missing direct parent assignment scope")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "First fixture", Body: "Complete the first bounded fixture."}, {Type: "queue_work_item", Project: "alpha", Recipient: second, Title: "Second fixture", Body: "Complete the second bounded fixture."}}}, nil
		case "scope_review", "scope_decision":
			scopeCalls.Add(1)
			return runtimeapi.Result{}, fmt.Errorf("unexpected scope round")
		case "work":
			if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
				return runtimeapi.Result{}, e
			}
			runtimeapi.NotifyStart(ctx)
			starts.Add(1)
			return runtimeapi.Result{Text: "Fixture complete."}, nil
		case "review":
			if req.DirectRootParentAssignment {
				return runtimeapi.Result{}, fmt.Errorf("receipt review confused with direct parent assignment")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted evidence."}}}, nil
		default:
			return runtimeapi.Result{Text: "Done."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	id := newID()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": id, "recipient": root, "text": "Please advance the active Alpha goal.\nDeliver the approved fixture with recorded evidence."} {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("ingress=%d %s", w.Code, w.Body.String())
	}
	until := time.Now().Add(12 * time.Second)
	for starts.Load() < 2 {
		if time.Now().After(until) {
			rows, _ := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
			if rows != nil {
				for rows.Next() {
					var k, s, d string
					_ = rows.Scan(&k, &s, &d)
					t.Log(k, s, d)
				}
				rows.Close()
			}
			t.Fatal("worker did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var task, assignment string
	var n int
	err := f.s.db.QueryRow(`SELECT t.id,j.id FROM tasks t JOIN task_origins o ON o.task_id=t.id JOIN jobs j ON j.task_id=t.id AND j.kind='assignment' WHERE o.message_id=?`, id).Scan(&task, &assignment)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind IN ('scope_review','scope_decision')`, task).Scan(&n); err != nil || n != 0 || scopeCalls.Load() != 0 || starts.Load() != 2 {
		t.Fatalf("scope=%d calls=%d starts=%d err=%v", n, scopeCalls.Load(), starts.Load(), err)
	}
	if err = f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=?`, task).Scan(&n); err != nil || n != 2 {
		t.Fatalf("start notices=%d err=%v", n, err)
	}
}

func TestDirectRootAssignmentRechecksAuthorityAtStart(t *testing.T) {
	for _, mode := range []string{"goal", "po", "stop", "hold", "approval", "race"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			gate := make(chan error, 1)
			var callback atomic.Bool
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Gated fixture", Body: "Perform only authorized fixture."}}}, nil
				case "assignment":
					if mode == "race" {
						f.s.startMu.Lock()
						ready := make(chan struct{})
						done := make(chan error, 1)
						go func() {
							close(ready)
							done <- runtimeapi.StartThroughGate(ctx, func() error { callback.Store(true); return nil })
						}()
						<-ready
						_, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID())
						f.s.startMu.Unlock()
						if err != nil {
							return runtimeapi.Result{}, err
						}
						e := <-done
						gate <- e
						return runtimeapi.Result{}, e
					}
					var err error
					switch mode {
					case "goal":
						_, err = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID())
					case "po":
						_, err = f.s.db.Exec(`UPDATE projects SET po_id='root' WHERE id='alpha'`)
					case "stop":
						_, err = f.s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
					case "hold":
						_, err = f.s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT j.id,j.task_id,j.project_id,j.agent_id,'assigned',j.source_id,j.source_id,'active' FROM jobs j WHERE j.id=?`, req.ID)
					case "approval":
						_, err = f.s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'approval','body','pending')`, newID(), req.TaskID, f.po)
					}
					if err != nil {
						return runtimeapi.Result{}, err
					}
					e := runtimeapi.StartThroughGate(ctx, func() error { callback.Store(true); return nil })
					gate <- e
					return runtimeapi.Result{}, e
				default:
					return runtimeapi.Result{Text: "done"}, nil
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			for k, v := range map[string]string{"id": newID(), "recipient": root, "text": "Advance the approved Alpha goal.\nKeep its controls."} {
				if e := mw.WriteField(k, v); e != nil {
					t.Fatal(e)
				}
			}
			if e := mw.Close(); e != nil {
				t.Fatal(e)
			}
			r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
			r.Header.Set("Content-Type", mw.FormDataContentType())
			w := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(w, r)
			if w.Code != 201 {
				t.Fatalf("ingress=%d", w.Code)
			}
			select {
			case e := <-gate:
				if e == nil || callback.Load() {
					t.Fatalf("%s allowed native start: %v", mode, e)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("assignment gate not reached")
			}
		})
	}
}

func TestDirectAssignmentChildRechecksGoalAtWorkerStart(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	gate := make(chan error, 1)
	var callback atomic.Bool
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Parent fixture", Body: "Perform approved work."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Child fixture", Body: "Perform scoped work."}}}, nil
		case "work":
			if _, e := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); e != nil {
				return runtimeapi.Result{}, e
			}
			e := runtimeapi.StartThroughGate(ctx, func() error { callback.Store(true); return nil })
			gate <- e
			return runtimeapi.Result{}, e
		default:
			return runtimeapi.Result{Text: "done"}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": newID(), "recipient": root, "text": "Advance the authorized goal.\nPerform the fixture."} {
		if e := mw.WriteField(k, v); e != nil {
			t.Fatal(e)
		}
	}
	if e := mw.Close(); e != nil {
		t.Fatal(e)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatalf("ingress=%d", w.Code)
	}
	select {
	case e := <-gate:
		if e == nil || callback.Load() {
			t.Fatalf("stale child allowed native start: %v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker gate not reached")
	}
}

func TestCreateProjectAndGoalPinSameResult(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	gate := make(chan error, 1)
	var callback atomic.Bool
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			if strings.Contains(req.Instructions, "This dedicated operator intake") {
				return runtimeapi.Result{Text: "No further fixture work is needed."}, nil
			}
			if !strings.Contains(req.Instructions, "emit create_project followed immediately by set_project_goal") {
				return runtimeapi.Result{}, fmt.Errorf("Root prompt omitted same-result goal guidance")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "freshgoal", Title: "Deliver fixture", Body: "Perform authorized work."}, {Type: "set_project_goal", Project: "freshgoal", Body: "Deliver the fixture."}}}, nil
		case "assignment":
			if !strings.Contains(req.Instructions, "Current active PO goal (project context, subject to the current assignment): Deliver the fixture.") {
				e := fmt.Errorf("first PO request is missing the explicitly requested goal")
				gate <- e
				return runtimeapi.Result{}, e
			}
			e := runtimeapi.StartThroughGate(ctx, func() error { callback.Store(true); return nil })
			gate <- e
			return runtimeapi.Result{Text: "Ready."}, e
		default:
			return runtimeapi.Result{Text: "done"}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range map[string]string{"id": newID(), "recipient": root, "text": "Create the project.\nSet the goal and start its work."} {
		if e := mw.WriteField(k, v); e != nil {
			t.Fatal(e)
		}
	}
	if e := mw.Close(); e != nil {
		t.Fatal(e)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatalf("ingress=%d", w.Code)
	}
	select {
	case e := <-gate:
		if e != nil || !callback.Load() {
			t.Fatalf("same-result goal invalidated assignment: %v", e)
		}
	case <-time.After(10 * time.Second):
		rows, _ := s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs`)
		if rows != nil {
			for rows.Next() {
				var k, st, d string
				_ = rows.Scan(&k, &st, &d)
				t.Log(k, st, d)
			}
			rows.Close()
		}
		t.Fatal("assignment not started")
	}
	var goal, assigned string
	if err := s.db.QueryRow(`SELECT rev.revision,d.goal_revision FROM direct_root_assignments d JOIN project_goal_revisions rev ON rev.project_id=d.project_id WHERE d.project_id='freshgoal'`).Scan(&goal, &assigned); err != nil || goal != assigned {
		t.Fatalf("goal binding %q %q: %v", goal, assigned, err)
	}
	var grants int
	if err := s.db.QueryRow(`SELECT count(*) FROM root_backlog_grants WHERE project_id='freshgoal'`).Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("creating the goal implied a backlog grant: %d (%v)", grants, err)
	}
	if status := postBacklogIntake(s, newID(), "/backlog freshgoal\nContinue the expressly authorized fixture work."); status != http.StatusCreated {
		t.Fatalf("explicit backlog intake status = %d", status)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM root_backlog_grants WHERE project_id='freshgoal' AND goal_revision=?`, goal).Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("backlog grant did not bind the new revision: %d (%v)", grants, err)
	}
}

func TestInvalidInitialGoalRollsBackProjectCreation(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	runner := fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.Kind != "operator_message" {
			return runtimeapi.Result{}, fmt.Errorf("invalid creation incorrectly enqueued %s", req.Kind)
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "create_project", Project: "invalidgoal", Title: "Provision a fixture", Body: "Do the scoped fixture work."},
			{Type: "set_project_goal", Project: "invalidgoal"},
		}}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	id := sendProjectPlanRequest(t, s, "Create the fixture project and set its goal.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE source_id=? AND status='completed' AND diagnostic LIKE '%goal objective must be%'`, id)
	for _, table := range []string{"agents", "tasks", "jobs", "project_goals", "project_goal_revisions", "root_backlog_grants"} {
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM " + table + " WHERE project_id='invalidgoal'").Scan(&n); err != nil || n != 0 {
			t.Fatalf("creation leaked into %s: %d (%v)", table, n, err)
		}
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM projects WHERE id='invalidgoal'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("creation leaked into projects: %d (%v)", n, err)
	}
}

func TestStaleDirectChildDoesNotStarveLaterSameWorker(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	var workerAttempts atomic.Int32
	firstGate := make(chan error, 1)
	secondStart := make(chan struct{}, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Fresh bounded task", Body: "Perform scoped fixture."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Scoped child", Body: "Inspect fixture."}}}, nil
		case "work":
			n := workerAttempts.Add(1)
			if n == 1 {
				if _, e := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); e != nil {
					return runtimeapi.Result{}, e
				}
				e := runtimeapi.StartThroughGate(ctx, func() error { return nil })
				firstGate <- e
				return runtimeapi.Result{}, e
			}
			if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
				return runtimeapi.Result{}, e
			}
			runtimeapi.NotifyStart(ctx)
			select {
			case secondStart <- struct{}{}:
			default:
			}
			return runtimeapi.Result{Text: "done"}, nil
		default:
			return runtimeapi.Result{Text: "done"}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	send := func() {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		for k, v := range map[string]string{"id": newID(), "recipient": root, "text": "Advance the active goal.\nPerform this scoped fixture."} {
			if e := mw.WriteField(k, v); e != nil {
				t.Fatal(e)
			}
		}
		if e := mw.Close(); e != nil {
			t.Fatal(e)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &b)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("ingress=%d", w.Code)
		}
	}
	send()
	select {
	case e := <-firstGate:
		if e == nil {
			t.Fatal("stale child started")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first gate not reached")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if e := f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id=? AND kind='work' AND status='completed' AND diagnostic LIKE '%authority%'`, f.worker).Scan(&n); e != nil {
			t.Fatal(e)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stale child did not settle")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var wakes int
	if e := f.s.db.QueryRow(`SELECT count(*) FROM po_followups WHERE trigger_id=(SELECT id FROM jobs WHERE agent_id=? AND kind='work' AND status='completed' AND diagnostic LIKE '%authority%' ORDER BY rowid LIMIT 1)`, f.worker).Scan(&wakes); e != nil || wakes != 0 {
		t.Fatalf("stale child woke PO: %d %v", wakes, e)
	}
	send()
	select {
	case <-secondStart:
	case <-time.After(10 * time.Second):
		t.Fatal("later same-worker job starved")
	}
	if workerAttempts.Load() != 2 {
		t.Fatalf("attempts=%d", workerAttempts.Load())
	}
}

// durableOperatorRootJob creates the app-owned Root turn that authenticates
// direct-assignment tests; the caller has already inserted the operator source.
func durableOperatorRootJob(tx *sql.Tx, source string) (job, error) {
	id := newID()
	_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed','{}',0)`, id, source)
	return job{ID: id, Agent: root, Source: source, Kind: "operator_message"}, err
}
