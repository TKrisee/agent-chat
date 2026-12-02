package service

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestJobTimingAttemptsLegacyAndScope(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := activeAssignment(t, s, task, po)
	if err := s.write(func(tx *sql.Tx) error { return timingClaim(tx, j.ID) }); err != nil {
		t.Fatal(err)
	}
	first := s.timingInvoke(j.ID)
	if first != 1 {
		t.Fatalf("first ordinal %d", first)
	}
	s.timingReturn(j.ID, first)
	if _, err := s.db.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error { return timingClaim(tx, j.ID) }); err != nil {
		t.Fatal(err)
	}
	second := s.timingInvoke(j.ID)
	if second != 2 {
		t.Fatalf("retry ordinal %d", second)
	}
	s.timingReturn(j.ID, second)
	if _, err := s.db.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	var total, settled int
	if err := s.db.QueryRow(`SELECT count(*),sum(settled_at IS NOT NULL) FROM job_attempt_timing WHERE job_id=?`, j.ID).Scan(&total, &settled); err != nil || total != 2 || settled != 2 {
		t.Fatalf("attempts=%d settled=%d err=%v", total, settled, err)
	}
	get := func(id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetPathValue("id", id)
		s.jobTiming(w, r)
		return w
	}
	if w := get(j.ID); w.Code != 200 || !strings.Contains(w.Body.String(), `"ordinal":2`) {
		t.Fatalf("timing %d %s", w.Code, w.Body.String())
	}
	legacy := newID()
	if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,task_id,source_id,'legacy','completed',request,0 FROM jobs WHERE id=?`, legacy, j.ID); err != nil {
		t.Fatal(err)
	}
	if w := get(legacy); w.Code != 200 || !strings.Contains(w.Body.String(), `"enqueued_at":null`) || !strings.Contains(w.Body.String(), `"attempts":[]`) {
		t.Fatalf("legacy %d %s", w.Code, w.Body.String())
	}
	member := newID()
	if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,task_id,source_id,'member','pending',request,0 FROM jobs WHERE id=?`, member, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO po_review_batch_history(leader_id,member_id) VALUES(?,?)`, j.ID, member); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, member); err != nil {
		t.Fatal(err)
	}
	var enqueued, memberSettled sql.NullInt64
	if err := s.db.QueryRow(`SELECT enqueued_at,settled_at FROM job_timing WHERE job_id=?`, member).Scan(&enqueued, &memberSettled); err != nil || !enqueued.Valid || !memberSettled.Valid {
		t.Fatalf("member timing: %v %v %v", enqueued, memberSettled, err)
	}
	if w := get(member); w.Code != 200 || !strings.Contains(w.Body.String(), `"attempts":[]`) || !strings.Contains(w.Body.String(), `"batch_leader_id":"`+j.ID+`"`) {
		t.Fatalf("member fabricated attempt: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.db.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)`, j.Source, po, po); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO project_team_retired(reset_id,kind,id) VALUES(?,'job',?)`, j.Source, j.ID); err != nil {
		t.Fatal(err)
	}
	if w := get(j.ID); w.Code == 200 {
		t.Fatal("retired job exposed")
	}
}

func TestJobTimingRecordsRunnerCall(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	var jobID string
	if err := s.write(func(tx *sql.Tx) error {
		source := newID()
		if err := addMessage(tx, source, operator, root, "operator", "status", "", ""); err != nil {
			return err
		}
		if err := s.enqueue(tx, agent{ID: root, Role: "root", Model: "model", Effort: "medium"}, "", "", source, "operator_message", "status"); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, source).Scan(&jobID)
	}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	runner := runnerFuncs{execute: func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
		if !runtimeapi.HasCommandObserver(ctx) {
			t.Error("runner received no command observer")
		}
		_ = runtimeapi.ObserveCommand(ctx, runtimeapi.CommandEvent{
			ID: "item_0", Command: "go version", Status: "completed", At: time.Now(),
		})
		started <- struct{}{}
		<-finish
		return runtimeapi.Result{Text: "done"}, nil
	}, recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
		return runtimeapi.Result{}, runtimeapi.Unknown, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, runner) }()
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner not invoked")
	}
	var enqueued, claimed, invoked int64
	var returned sql.NullInt64
	if err := s.db.QueryRow(`SELECT t.enqueued_at,a.claimed_at,a.invoked_at,a.returned_at FROM job_timing t JOIN job_attempt_timing a ON a.job_id=t.job_id WHERE t.job_id=?`, jobID).Scan(&enqueued, &claimed, &invoked, &returned); err != nil || enqueued > claimed || claimed > invoked || returned.Valid {
		t.Fatalf("initial timestamps %d %d %d %v %v", enqueued, claimed, invoked, returned, err)
	}
	close(finish)
	history := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(history, httptest.NewRequest(http.MethodGet, "/api/jobs/"+jobID+"/timing", nil))
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"agent_id":"root"`) || !strings.Contains(history.Body.String(), `"command":"go version"`) {
		t.Fatalf("runner observation: %d %s", history.Code, history.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var settled sql.NullInt64
		err := s.db.QueryRow(`SELECT settled_at FROM job_timing WHERE job_id=?`, jobID).Scan(&settled)
		if err == nil && settled.Valid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not settle")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var finished, settled int64
	if err := s.db.QueryRow(`SELECT returned_at,settled_at FROM job_attempt_timing WHERE job_id=?`, jobID).Scan(&finished, &settled); err != nil || finished < invoked || settled < finished {
		t.Fatalf("final timestamps %d %d %v", finished, settled, err)
	}
}
