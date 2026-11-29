package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"testing"
)

func TestBlockedChildWakesParentWhileSiblingRuns(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	other := newID()
	if _, err := s.db.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO agents VALUES(?,'Other','worker','alpha','model','medium')`, other); err != nil {
		t.Fatal(err)
	}
	if err := s.complete(activeAssignment(t, s, parent, po), runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Title: "Blocked", Body: "First", Recipient: worker}, {Type: "queue_work_item", Title: "Independent", Body: "Second", Recipient: other}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	planning, err := s.claim(map[string]bool{worker: true, other: true})
	if err != nil || planning == nil || planning.Kind != "po_followup" {
		t.Fatalf("planning: %+v %v", planning, err)
	}
	first, err := s.claim(map[string]bool{po: true, other: true})
	if err != nil || first == nil || first.Kind != "work" {
		t.Fatalf("first: %+v %v", first, err)
	}
	sibling, err := s.claim(map[string]bool{po: true, worker: true})
	if err != nil || sibling == nil || sibling.Kind != "work" {
		rows, _ := s.db.Query(`SELECT kind,status,COALESCE(diagnostic,''),agent_id FROM jobs ORDER BY rowid`)
		if rows != nil {
			for rows.Next() {
				var k, st, d, a string
				_ = rows.Scan(&k, &st, &d, &a)
				t.Logf("%s %s %s %s", k, st, d, a)
			}
			rows.Close()
		}
		t.Fatalf("sibling: %+v %v", sibling, err)
	}
	if err = s.disposition(first.ID, "uncertain", "fixture unknown", 0); err != nil {
		t.Fatal(err)
	}
	if err = s.complete(*planning, runtimeapi.Result{Text: "Continue independently."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	wake, err := s.claim(map[string]bool{worker: true, other: true})
	if err != nil || wake == nil || wake.Kind != "po_followup" || wake.Task != parent {
		t.Fatalf("blocked wake: %+v %v", wake, err)
	}
	var status string
	if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, sibling.ID).Scan(&status); err != nil || status != "submitted" {
		t.Fatalf("sibling changed: %s %v", status, err)
	}
	if err = s.complete(*wake, runtimeapi.Result{Text: "Waiting."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err = s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("undelivered event %d: %v", n, err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'`, parent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("duplicate pending wake %d: %v", n, err)
	}
	var assignment, source string
	if err = s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&assignment, &source); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, assignment, parent, po, source, source); err != nil {
		t.Fatal(err)
	}
	if err = s.disposition(sibling.ID, "uncertain", "second fixture unknown", 0); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&n); err != nil || n != 1 {
		t.Fatalf("held parent event %d: %v", n, err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'`, parent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("held parent woke %d: %v", n, err)
	}
}
