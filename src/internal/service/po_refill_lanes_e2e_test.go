package service

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestAcceptedOutcomeRefillsFreedLaneWhileSiblingRuns(t *testing.T) {
	s := openTest(t, t.TempDir())
	slowStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	refillStarted := make(chan struct{}, 1)
	var fastStarts atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "refill", Title: "Authorized work", Body: "Plan independent work."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Slow"}, {Type: "create_worker", Title: "Fast"}, {Type: "queue_work_item", Recipient: "Slow", Title: "Long task", Body: "Do long work.", PlanKey: "slow"}, {Type: "queue_work_item", Recipient: "Fast", Title: "First fast", Body: "Do fast work.", PlanKey: "fast"}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			var name string
			if err := s.db.QueryRow(`SELECT name FROM agents WHERE id=?`, req.AgentID).Scan(&name); err != nil {
				return runtimeapi.Result{}, err
			}
			if name == "Slow" {
				select {
				case slowStarted <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			} else if fastStarts.Add(1) == 2 {
				select {
				case refillStarted <- struct{}{}:
				default:
				}
			}
			return runtimeapi.Result{Text: "Scoped work complete."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact receipt."}}}, nil
		case "po_followup":
			var delivered int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events e JOIN jobs j ON j.source_id=e.delivered_source_id JOIN jobs review ON review.id=e.job_id JOIN messages receipt ON receipt.id=review.source_id JOIN agents worker ON worker.id=receipt.sender WHERE j.id=? AND worker.name='Fast'`, req.ID).Scan(&delivered); err != nil {
				return runtimeapi.Result{}, err
			}
			if delivered > 0 && fastStarts.Load() == 1 {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Recipient: "Fast", Title: "Next independent", Body: "Do distinct work.", PlanKey: "next-fast"}}}, nil
			}
			return runtimeapi.Result{Text: "No additional work."}, nil
		}
		return runtimeapi.Result{Text: "Recorded."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Set up authorized independent work.")
	select {
	case <-slowStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("long sibling did not start")
	}
	select {
	case <-refillStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("freed worker did not start next work while sibling ran")
	}
	var active, events int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN agents a ON a.id=j.agent_id WHERE a.name='Slow' AND j.kind='work' AND j.status='running'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("long sibling active=%d %v", active, err)
	}
	if err := s.db.QueryRow(`SELECT count(DISTINCT e.delivered_source_id) FROM po_parent_outcome_events e JOIN jobs j ON j.source_id=e.delivered_source_id JOIN jobs r ON r.id=e.job_id JOIN messages m ON m.id=r.source_id JOIN agents a ON a.id=m.sender WHERE a.name='Fast' AND j.kind='po_followup'`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("outcome delivery=%d %v", events, err)
	}
}

func TestRefillFreedLaneHonorsReadyWorkCapacityAndDedup(t *testing.T) {
	for _, mode := range []string{"eligible", "ready pending", "capacity full", "delivered", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			defer s.Close()
			po, fast, slow, parent, child, other, receipt, review, work, source := newID(), newID(), newID(), newID(), newID(), newID(), newID(), newID(), newID(), newID()
			if err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO projects VALUES('alpha','Alpha',?,'/tmp',0)`, po); e != nil {
					return e
				}
				for _, a := range []struct{ id, name, role string }{{po, "PO", "po"}, {fast, "Fast", "worker"}, {slow, "Slow", "worker"}} {
					if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,?,'alpha','model','high')`, a.id, a.name, a.role); e != nil {
						return e
					}
				}
				for _, v := range []struct{ id, status string }{{parent, "assigned"}, {child, "completed"}, {other, "queued"}} {
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','fixture',?,?)`, v.id, v.status, po); e != nil {
						return e
					}
				}
				for _, c := range []string{child, other} {
					if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, c); e != nil {
						return e
					}
				}
				if e := addMessage(tx, source, po, fast, "po", "Scoped instruction", "alpha", child); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, fast, po, "worker", "Completed receipt", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed',X'7B7D',0)`, work, fast, child, source); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'review','completed',X'7B7D',X'7B7D',0)`, review, po, child, receipt); e != nil {
					return e
				}
				report := newID()
				if e := addMessage(tx, report, po, po, "po", "Accepted receipt", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, child, report, review); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) VALUES(?,?,?)`, review, parent, child); e != nil {
					return e
				}
				slowSource := newID()
				if e := addMessage(tx, slowSource, po, slow, "po", "Long work", "alpha", other); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','running',X'7B7D',0)`, newID(), slow, other, slowSource); e != nil {
					return e
				}
				switch mode {
				case "ready pending":
					if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, t.TempDir()); e != nil {
						return e
					}
					qtask, qsource := newID(), newID()
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','next','queued',?)`, qtask, fast); e != nil {
						return e
					}
					if e := addMessage(tx, qsource, po, fast, "po", "Next work", "alpha", qtask); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','pending',X'7B7D',0)`, newID(), fast, qtask, qsource); e != nil {
						return e
					}
				case "capacity full":
					if _, e := tx.Exec(`INSERT INTO concurrency_settings(id,capacity) VALUES(1,1)`); e != nil {
						return e
					}
				case "delivered":
					if _, e := tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=? WHERE job_id=?`, source, review); e != nil {
						return e
					}
				case "uncertain":
					if _, e := tx.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, work); e != nil {
						return e
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var got bool
			if err := s.write(func(tx *sql.Tx) error { var e error; got, e = s.refillFreedLane(tx, parent, "alpha", po); return e }); err != nil {
				t.Fatal(err)
			}
			if got != (mode == "eligible") {
				t.Fatalf("refill=%v", got)
			}
		})
	}
}
