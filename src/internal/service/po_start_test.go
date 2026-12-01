package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

type poStartFixture struct{ entered, launch, fired, release chan struct{} }

func (r poStartFixture) Execute(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
	close(r.entered)
	select {
	case <-r.launch:
	case <-ctx.Done():
		return runtimeapi.Result{}, ctx.Err()
	}
	runtimeapi.NotifyStart(ctx)
	runtimeapi.NotifyStart(ctx)
	close(r.fired)
	select {
	case <-r.release:
	case <-ctx.Done():
	}
	return runtimeapi.Result{}, errors.New("fixture ended")
}

type poTurnLaunchFixture struct{ entered, launch, started, release chan struct{} }

func (r poTurnLaunchFixture) Execute(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
	close(r.entered)
	select {
	case <-r.launch:
	case <-ctx.Done():
		return runtimeapi.Result{}, ctx.Err()
	}
	if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
		return runtimeapi.Result{}, err
	}
	runtimeapi.NotifyStart(ctx)
	runtimeapi.NotifyStart(ctx)
	close(r.started)
	select {
	case <-r.release:
	case <-ctx.Done():
		return runtimeapi.Result{}, ctx.Err()
	}
	return runtimeapi.Result{Text: "Recorded."}, nil
}
func (r poTurnLaunchFixture) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	return runtimeapi.Result{}, runtimeapi.Unknown, nil
}

func TestProjectOwnerTurnStatusRequiresNativeStart(t *testing.T) {
	for _, kind := range []string{"po_continue", "po_followup", "review"} {
		t.Run(kind, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			defer s.Close()
			po, task, source, id := newID(), newID(), newID(), newID()
			err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO projects VALUES('alpha','Alpha',?,'/tmp',0)`, po); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'PO','po','alpha','model','high')`, po); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','task','assigned',?)`, task, po); e != nil {
					return e
				}
				if e := addMessage(tx, source, "service", po, "system", "Scoped turn", "alpha", task); e != nil {
					return e
				}
				if kind == "po_followup" {
					assignment, trigger := newID(), newID()
					if e := addMessage(tx, assignment, root, po, "root", "Authorized assignment", "alpha", task); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'assignment','completed',X'7B7D',0)`, trigger, po, task, assignment); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, trigger, assignment); e != nil {
						return e
					}
				}
				req := runtimeapi.Request{ID: id, AgentID: po, Role: "po", ProjectID: "alpha", TaskID: task, Kind: kind, Workspace: t.TempDir(), Model: "model", Effort: "high"}
				data, e := json.Marshal(req)
				if e != nil {
					return e
				}
				_, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,?,'pending',?,0)`, id, po, task, source, kind, data)
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil {
				t.Fatalf("claim=%+v %v", j, err)
			}
			r := poTurnLaunchFixture{make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- s.runJob(context.Background(), r, *j) }()
			select {
			case <-r.entered:
			case err := <-done:
				t.Fatalf("did not enter: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("runtime did not enter")
			}
			var status string
			if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status != "submitted" {
				t.Fatalf("before launch=%s %v", status, err)
			}
			close(r.launch)
			select {
			case <-r.started:
			case err := <-done:
				t.Fatalf("start withheld: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("start callback missing")
			}
			if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status != "running" {
				t.Fatalf("after launch=%s %v", status, err)
			}
			var notices int
			if err = s.db.QueryRow(`SELECT count(*) FROM workflow_notices WHERE event_key=?`, "start:"+id).Scan(&notices); err != nil || notices != 0 {
				t.Fatalf("extra notice=%d %v", notices, err)
			}
			close(r.release)
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status == "running" {
				t.Fatalf("settlement=%s %v", status, err)
			}
			if err = s.ownerTurnStarted(*j); err != nil {
				t.Fatal(err)
			}
			var late string
			if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&late); err != nil || late != status {
				t.Fatalf("late callback=%s %v", late, err)
			}
		})
	}
}

func TestProjectOwnerTurnWithheldDoesNotShowWorking(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	source, id := newID(), newID()
	err := s.write(func(tx *sql.Tx) error {
		if e := addMessage(tx, source, "service", po, "system", "Scoped turn", "alpha", task); e != nil {
			return e
		}
		data, e := json.Marshal(runtimeapi.Request{ID: id, AgentID: po, Role: "po", ProjectID: "alpha", TaskID: task, Kind: "po_continue", Workspace: t.TempDir(), Model: "model", Effort: "high"})
		if e != nil {
			return e
		}
		_, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_continue','pending',?,0)`, id, po, task, source, data)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim=%+v %v", j, err)
	}
	r := poTurnLaunchFixture{make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.runJob(context.Background(), r, *j) }()
	select {
	case <-r.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not enter")
	}
	if _, err = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
		t.Fatal(err)
	}
	close(r.launch)
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("withheld launch did not settle")
	}
	var status string
	if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, j.ID).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("withheld status=%s %v", status, err)
	}
	select {
	case <-r.started:
		t.Fatal("start notification fired")
	default:
	}
}

func TestProjectOwnerTurnStartPreservesStaleStates(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	other, source, id := newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Other','po','alpha','model','high')`, other); e != nil {
			return e
		}
		if e := addMessage(tx, source, "service", po, "system", "Scoped turn", "alpha", task); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_followup','pending',X'7B7D',0)`, id, po, task, source)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	j := job{ID: id, Project: "alpha", Agent: po, Task: task, Kind: "po_followup"}
	for _, status := range []string{"pending", "uncertain", "completed"} {
		if _, err := s.db.Exec(`UPDATE jobs SET status=? WHERE id=?`, status, id); err != nil {
			t.Fatal(err)
		}
		if err := s.ownerTurnStarted(j); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&got); err != nil || got != status {
			t.Fatalf("%s became %s: %v", status, got, err)
		}
	}
	if _, err := s.db.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE projects SET po_id=? WHERE id='alpha'`, other); err != nil {
		t.Fatal(err)
	}
	if err := s.ownerTurnStarted(j); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&got); err != nil || got != "submitted" {
		t.Fatalf("changed owner=%s %v", got, err)
	}
}
func (r poStartFixture) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	return runtimeapi.Result{}, runtimeapi.Unknown, nil
}
func TestProjectOwnerAssignmentLaunchIsConfirmedOnce(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	po, task, source := newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO projects VALUES('alpha','Alpha',?,'/tmp',0)", po); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents VALUES(?,?,'po','alpha','model','high')", po, "Alpha PO"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','task','assigned',?)", task, po); err != nil {
			return err
		}
		if err := addMessage(tx, source, root, po, "root", "private assignment", "alpha", task); err != nil {
			return err
		}
		return s.enqueue(tx, agent{ID: po, Role: "po", Project: "alpha", Model: "model", Effort: "high"}, "alpha", task, source, "assignment", "private assignment")
	}); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %+v %v", j, err)
	}
	fixture := poStartFixture{make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.runJob(context.Background(), fixture, *j) }()
	defer func() { close(fixture.release); <-done }()
	select {
	case <-fixture.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("assignment did not enter runtime")
	}
	var count int
	var status string
	if err = s.db.QueryRow("SELECT count(*) FROM workflow_notices WHERE event_key=?", "start:"+j.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("notice before start: %d %v", count, err)
	}
	if err = s.db.QueryRow("SELECT status FROM jobs WHERE id=?", j.ID).Scan(&status); err != nil || status != "submitted" {
		t.Fatalf("prelaunch status %s %v", status, err)
	}
	close(fixture.launch)
	select {
	case <-fixture.fired:
	case <-time.After(5 * time.Second):
		t.Fatal("start callback missing")
	}
	var text, room string
	if err = s.db.QueryRow(`SELECT m.text,m.room_id FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key=?`, "start:"+j.ID).Scan(&text, &room); err != nil {
		t.Fatal(err)
	}
	if room != "group:alpha" || text != "Project owner run launched locally; agent acknowledgment is pending." {
		t.Fatalf("wrong notice: %q %q", room, text)
	}
	if err = s.db.QueryRow("SELECT status FROM jobs WHERE id=?", j.ID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("running status %s %v", status, err)
	}
	if err = s.db.QueryRow("SELECT count(*) FROM workflow_notices WHERE event_key=?", "start:"+j.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate start notices: %d %v", count, err)
	}
	if _, err = s.db.Exec("UPDATE jobs SET status='uncertain' WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.ownerAssignmentStarted(*j); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow("SELECT status FROM jobs WHERE id=?", j.ID).Scan(&status); err != nil || status != "uncertain" {
		t.Fatalf("late callback changed outcome: %s %v", status, err)
	}
}
