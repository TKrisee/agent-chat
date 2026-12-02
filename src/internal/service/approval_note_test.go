package service

import (
	"agentchat/src/internal/runtimeapi"
	"bytes"
	"context"
	"database/sql"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApprovalDecisionNoteIsDurableAndPrivate(t *testing.T) {
	for _, decision := range []string{"approved", "denied"} {
		t.Run(decision, func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			id := newID()
			if err := s.write(func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Choose.','pending')`, id, task, po)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			post := func(payload string) int {
				r := httptest.NewRequest("POST", "/api/approvals/"+id, strings.NewReader(payload))
				r.Header.Set("Content-Type", "application/json")
				r.SetPathValue("id", id)
				w := httptest.NewRecorder()
				s.decideApproval(w, r)
				return w.Code
			}
			if got := post(`{"decision":"` + decision + `","note":"  scoped note  "}`); got != 200 {
				t.Fatalf("decision status %d", got)
			}
			if got := post(`{"decision":"` + decision + `","note":"different retry"}`); got != 409 {
				t.Fatalf("retry %d", got)
			}
			if got := post(`{"decision":"` + decision + `"}`); got != 200 {
				t.Fatalf("legacy retry %d", got)
			}
			state, err := s.state()
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Approvals) != 1 || state.Approvals[0].DecisionNote != "scoped note" {
				t.Fatalf("notes %+v", state.Approvals)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil || j.Kind != "approval_"+decision {
				t.Fatalf("job %+v %v", j, err)
			}
			found := strings.Contains(j.Request.Instructions, "scoped note")
			for _, m := range j.Request.Context {
				if strings.Contains(m.Text, "scoped note") {
					found = true
				}
			}
			if !found {
				t.Fatal("decision note missing from PO context")
			}
			var n int
			if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE room_id='group:alpha' AND instr(text,'scoped note')>0`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("group leak %d %v", n, err)
			}
		})
	}
}

func TestDeniedDecisionSchedulesIndependentPlanning(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	defer s.Close()
	id := newID()
	const note = "Please provide a Settings concept image first. I cannot decide from prose."
	const brief = "Produce a Settings concept image for evidence only. Leave the application and deployment unchanged."
	if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Adopt the proposed Settings UI.','pending')`, id, task, po); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/approvals/"+id, strings.NewReader(`{"decision":"denied","note":"`+note+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.decideApproval(w, r)
	if w.Code != 200 {
		t.Fatalf("decision: %d", w.Code)
	}
	denial, err := s.claim(nil)
	if err != nil || denial == nil || denial.Kind != "approval_denied" {
		t.Fatalf("claim: %+v %v", denial, err)
	}
	run := func(j job, execute func(runtimeapi.Request) runtimeapi.Result) {
		t.Helper()
		runner := runnerFuncs{execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return execute(req), nil
		}}
		if err := s.runJob(context.Background(), runner, j); err != nil {
			t.Fatal(err)
		}
	}
	run(*denial, func(req runtimeapi.Request) runtimeapi.Result {
		if !req.POApprovalDenialAck || !strings.Contains(req.Instructions, "do not create or revise project evidence yourself") {
			t.Fatal("denial did not get acknowledgment scope")
		}
		return runtimeapi.Result{Text: "Understood."}
	})
	follow := followupClaim(t, s)
	run(follow, func(req runtimeapi.Request) runtimeapi.Result {
		var found bool
		for _, m := range req.Context {
			if m.ID == denial.Source && m.Sender == operator && m.Role == "operator" && strings.Contains(m.Text, note) {
				found = true
			}
		}
		if !found || !strings.Contains(req.Instructions, "delegate the missing evidence") {
			t.Fatal("exact operator denial and evidence delegation guidance missing")
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Settings concept image", Body: brief}}}
	})
	child, err := s.claim(nil)
	if err != nil || child == nil || child.Agent != worker || child.Task == task || child.Project != "alpha" {
		t.Fatalf("worker claim: %+v %v", child, err)
	}
	var concept bytes.Buffer
	if err := png.Encode(&concept, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	run(*child, func(req runtimeapi.Request) runtimeapi.Result {
		if req.Role != "worker" || !strings.Contains(req.Instructions, brief) {
			t.Fatalf("worker did not receive the scoped assignment: %+v", req)
		}
		path := filepath.Join(req.Workspace, "settings-concept.png")
		if err := os.WriteFile(path, concept.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		return runtimeapi.Result{Text: "Concept evidence prepared for review.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "settings-concept.png", MediaType: "image/png"}}}
	})
	var received []byte
	if err := s.db.QueryRow(`SELECT a.content FROM attachments a JOIN messages m ON m.id=a.message_id WHERE a.name='settings-concept.png' AND a.media_type='image/png' AND m.sender=? AND m.recipient=? AND m.task_id=?`, worker, po, child.Task).Scan(&received); err != nil || !bytes.Equal(received, concept.Bytes()) {
		t.Fatalf("worker image did not reach the PO intact: %v", err)
	}
	var status string
	var parent, approvals, rootJobs int
	if err := s.db.QueryRow(`SELECT status, (SELECT count(*) FROM po_work_items WHERE parent_task_id=? AND child_task_id=?), (SELECT count(*) FROM approvals WHERE task_id=?), (SELECT count(*) FROM jobs WHERE agent_id=? AND task_id IN (?,?)) FROM approvals WHERE id=?`, task, child.Task, task, root, task, child.Task, id).Scan(&status, &parent, &approvals, &rootJobs); err != nil || status != "denied" || parent != 1 || approvals != 1 || rootJobs != 0 {
		t.Fatalf("decision=%q child links=%d approvals=%d Root jobs=%d: %v", status, parent, approvals, rootJobs, err)
	}
}

func TestDeniedPlanningWaitsForOrdinaryChildOutcome(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	defer s.Close()
	assignment, err := scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE task_id=? AND kind='assignment'`, task))
	if err != nil {
		t.Fatal(err)
	}
	assignment.Request.Role = "po"
	if err = s.write(func(tx *sql.Tx) error {
		return s.applyResult(tx, assignment.job, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Existing visual research", Body: "Independent research."}}}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	runNext := func(kind string, excluded map[string]bool, result runtimeapi.Result) job {
		t.Helper()
		j, err := s.claim(excluded)
		if err != nil || j == nil || j.Kind != kind {
			t.Fatalf("want %s, got %+v: %v", kind, j, err)
		}
		if err = s.runJob(context.Background(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return result, nil
		}), *j); err != nil {
			t.Fatal(err)
		}
		return *j
	}
	runNext("po_followup", map[string]bool{worker: true}, runtimeapi.Result{Text: "Awaiting independent research."})
	id := newID()
	const note = "Please provide a concept image before I decide."
	if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Adopt the proposed Settings UI.','pending')`, id, task, po); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/approvals/"+id, strings.NewReader(`{"decision":"denied","note":"`+note+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.decideApproval(w, r)
	if w.Code != 200 {
		t.Fatalf("decision: %d", w.Code)
	}
	denial := runNext("approval_denied", map[string]bool{worker: true}, runtimeapi.Result{Text: "Acknowledged."})
	var queued int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND agent_id=? AND status='pending'`, task, po).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("extra planning while child still active: %d %v", queued, err)
	}
	runNext("work", nil, runtimeapi.Result{Text: "Independent research complete."})
	runNext("review", nil, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted original research."}}})
	follow := runNext("po_followup", nil, runtimeapi.Result{Text: "The decision remains denied."})
	found := false
	for _, m := range follow.Request.Context {
		found = found || m.ID == denial.Source && m.Sender == operator && m.Role == "operator" && strings.Contains(m.Text, note)
	}
	if !found || !strings.Contains(follow.Request.Instructions, "delegate the missing evidence") {
		t.Fatal("ordinary planning wake lost the exact deferred denial note")
	}
	var deliveries int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_denial_followthrough d JOIN jobs j ON j.source_id=d.followup_source_id WHERE d.denial_job_id=? AND j.id=?`, denial.ID, follow.ID).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("deferred note delivery: %d %v", deliveries, err)
	}
}

func TestPendingApprovalStopsTaskReport(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Choose.','pending')`, newID(), task, po); err != nil {
		t.Fatal(err)
	}
	err := s.write(func(tx *sql.Tx) error {
		a, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		return s.applyAction(tx, a, job{Task: task, Project: "alpha", Agent: po}, runtimeapi.Action{Type: "report", Body: "Done"})
	})
	if err == nil || !strings.Contains(err.Error(), "pending operator approval") {
		t.Fatalf("report error: %v", err)
	}
}

func TestDeniedTurnCannotDispatch(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	err := s.write(func(tx *sql.Tx) error {
		return s.applyResult(tx, job{Task: task, Project: "alpha", Agent: po, Kind: "approval_denied", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: "Worker", Title: "Denied", Body: "Work"}}}, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "denial cannot dispatch") {
		t.Fatalf("denied dispatch error: %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, task).Scan(&n); err != nil || n != 0 {
		t.Fatalf("work=%d: %v", n, err)
	}
}

func TestPOApprovalDenialAckCannotAskAgainOrHold(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := job{Task: task, Project: "alpha", Agent: po, Kind: "approval_denied", Request: runtimeapi.Request{Role: "po", POApprovalDenialAck: true}}
	for _, action := range []string{"request_approval", "hold_task"} {
		err := s.write(func(tx *sql.Tx) error {
			return s.applyResult(tx, j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: action, Title: "Settings", Body: "Reopen the denied choice."}}}, nil)
		})
		if err == nil || !strings.Contains(err.Error(), "denial acknowledgment cannot contain actions") {
			t.Errorf("%s acknowledgment error: %v", action, err)
		}
	}
	var approvals, holds int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM approvals WHERE task_id=?), (SELECT count(*) FROM task_holds WHERE task_id=?)`, task, task).Scan(&approvals, &holds); err != nil || approvals != 0 || holds != 0 {
		t.Fatalf("unexpected acknowledgment effects: approvals=%d holds=%d err=%v", approvals, holds, err)
	}
}

func TestPendingApprovalStopsNewWorkOnSameTask(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Choose.','pending')`, newID(), task, po); err != nil {
		t.Fatal(err)
	}
	err := s.write(func(tx *sql.Tx) error {
		return s.applyResult(tx, job{Task: task, Project: "alpha", Agent: po, Kind: "po_followup", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: "Worker", Title: "New", Body: "Work"}}}, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "pending operator approval") {
		t.Fatalf("dispatch error: %v", err)
	}
}

func TestApprovalDecisionKeepsExactReviewReceipt(t *testing.T) {
	for _, phase := range []string{"review", "accepted"} {
		t.Run(phase, func(t *testing.T) {
			s, review, _, worker, _ := childReviewFixture(t)
			defer s.Close()
			requester := review
			if phase == "accepted" {
				if err := s.complete(review, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: worker}}}, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				requester = followupClaim(t, s)
			}
			if err := s.complete(requester, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: "alpha", Title: "Choose", Body: "Decision required."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var approval string
			if err := s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND status='pending'`, review.Task).Scan(&approval); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"approved","note":"Use the selected option."}`))
			r.Header.Set("Content-Type", "application/json")
			r.SetPathValue("id", approval)
			w := httptest.NewRecorder()
			s.decideApproval(w, r)
			if w.Code != 200 {
				t.Fatalf("decision=%d", w.Code)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil || j.Kind != "approval_approved" {
				t.Fatalf("approval job: %+v %v", j, err)
			}
			if err := s.complete(*j, runtimeapi.Result{Text: "Acknowledged."}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			follow := followupClaim(t, s)
			var note, receipt bool
			for _, m := range follow.Request.Context {
				if strings.Contains(m.Text, "Use the selected option.") {
					note = true
				}
				if m.ID == review.Source {
					receipt = true
				}
			}
			if !note || !receipt {
				t.Fatalf("note=%v receipt=%v", note, receipt)
			}
		})
	}
}
