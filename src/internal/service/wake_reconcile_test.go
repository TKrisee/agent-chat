package service

import (
	"database/sql"
	"net/http/httptest"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestDeferredParentWakeAfterPlanningCompletes(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	if err := s.complete(activeAssignment(t, s, parent, po), runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Title: "First", Body: "Work", Recipient: worker},
		{Type: "queue_work_item", Title: "Dependent", Body: "Follow", Recipient: worker, DependsOn: []string{"First"}},
	}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	planning, err := s.claim(map[string]bool{worker: true})
	if err != nil || planning == nil || planning.Kind != "po_followup" {
		t.Fatalf("planning: %+v %v", planning, err)
	}
	work, err := s.claim(map[string]bool{po: true})
	if err != nil || work == nil || work.Kind != "work" {
		t.Fatalf("work: %+v %v", work, err)
	}
	if err := s.disposition(work.ID, "uncertain", "unknown outcome", 0); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending=%d %v", pending, err)
	}
	if err := s.complete(*planning, runtimeapi.Result{Text: "Waiting"}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	wake, err := s.claim(map[string]bool{worker: true})
	if err != nil || wake == nil || wake.Kind != "po_followup" || wake.Task != parent {
		t.Fatalf("wake: %+v %v", wake, err)
	}
	if err := s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("undelivered=%d %v", n, err)
	}
	if err := s.complete(*wake, runtimeapi.Result{Text: "I will continue independent planning."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claim(map[string]bool{worker: true})
	if err != nil || next == nil || next.Kind != "po_followup" || next.Task != parent {
		t.Fatalf("follow-through stopped on dependency-waiting child: %+v %v", next, err)
	}
}

func TestStoppedProjectReconcilesParentOutcomeOnResume(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	if err := s.complete(activeAssignment(t, s, parent, po), runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Title: "First", Body: "Work", Recipient: worker},
		{Type: "queue_work_item", Title: "Dependent", Body: "Follow", Recipient: worker, DependsOn: []string{"First"}},
	}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	planning, err := s.claim(map[string]bool{worker: true})
	if err != nil || planning == nil {
		t.Fatalf("planning: %v", err)
	}
	if err := s.complete(*planning, runtimeapi.Result{Text: "Waiting"}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	work, err := s.claim(map[string]bool{po: true})
	if err != nil || work == nil || work.Kind != "work" {
		t.Fatalf("work: %+v %v", work, err)
	}
	if _, err := s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
		t.Fatal(err)
	}
	if err := s.disposition(work.ID, "uncertain", "unknown", 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&n); err != nil || n != 1 {
		t.Fatalf("pending=%d %v", n, err)
	}
	w := httptest.NewRecorder()
	s.setStop(w, "alpha", false)
	if w.Code != 200 {
		t.Fatalf("resume status=%d", w.Code)
	}
	wake, err := s.claim(map[string]bool{worker: true})
	if err != nil || wake == nil || wake.Kind != "po_followup" || wake.Task != parent {
		t.Fatalf("wake: %+v %v", wake, err)
	}
}

func TestParentWakeWithUncertaintyFencedQueuedWorker(t *testing.T) {
	for _, mode := range []string{"fenced", "runnable", "running"} {
		t.Run(mode, func(t *testing.T) {
			s, parent, child, worker := parentReportFixture(t)
			defer s.Close()
			if _, err := s.db.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, parent); err != nil {
				t.Fatal(err)
			}
			var po, completed string
			if err := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='review'`, child).Scan(&completed); err != nil {
				t.Fatal(err)
			}
			j := job{ID: newID(), Project: "alpha", Task: parent, Kind: "po_followup"}
			if err := s.write(func(tx *sql.Tx) error {
				a, e := getAgent(tx, po)
				if e != nil {
					return e
				}
				return s.queuePOWorkItem(tx, j, a, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Future independent work", Body: "Work"})
			}); err != nil {
				t.Fatal(err)
			}
			var queued string
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE agent_id=? AND kind='work' AND status='pending'`, worker).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			if mode != "runnable" {
				id, source := newID(), newID()
				if err := s.write(func(tx *sql.Tx) error {
					if e := addMessage(tx, source, po, worker, "po", "uncertain earlier work", "alpha", child); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,?,?,'work','uncertain',request,0 FROM jobs WHERE id=?`, id, child, source, queued)
					return e
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "running" {
				if _, err := s.db.Exec(`UPDATE jobs SET status='running' WHERE id=?`, queued); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "fenced" {
				if _, err := s.db.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) VALUES(?,?,?)`, completed, parent, child); err != nil {
					t.Fatal(err)
				}
				dir := s.dir
				s.Close()
				var err error
				s, err = Open(Options{Directory: dir})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
			} else if err := s.write(func(tx *sql.Tx) error {
				return s.maybeFollowParent(tx, job{ID: completed, Task: child, Project: "alpha"})
			}); err != nil {
				t.Fatal(err)
			}
			var wakes int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND delivered_source_id IS NOT NULL`, completed).Scan(&wakes); err != nil {
				t.Fatal(err)
			}
			if (wakes == 1) != (mode == "fenced") {
				t.Fatalf("mode=%s delivered=%d", mode, wakes)
			}
			if err := s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
			var turns int
			if err := s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN po_parent_outcome_events e ON e.delivered_source_id=j.source_id WHERE e.job_id=? AND j.kind='po_followup'`, completed).Scan(&turns); err != nil {
				t.Fatal(err)
			}
			if turns != wakes {
				t.Fatalf("duplicate or missing followup=%d delivered=%d", turns, wakes)
			}
			var status string
			if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, queued).Scan(&status); err != nil {
				t.Fatal(err)
			}
			want := "pending"
			if mode == "running" {
				want = "running"
			}
			if status != want {
				t.Fatalf("queued status=%s", status)
			}
		})
	}
}
