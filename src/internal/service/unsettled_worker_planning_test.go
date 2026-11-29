package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"strings"
	"testing"
)

func TestUncertainWorkerBatchCorrectsWithoutEffects(t *testing.T) {
	s, parent, po, busy := continuationFixture(t)
	defer s.Close()
	other, oldTask, source := newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, other, "Available"); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','prior','blocked',?)`, oldTask, busy); e != nil {
			return e
		}
		if e := addMessage(tx, source, po, busy, "po", "prior work", "alpha", oldTask); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, newID(), busy, oldTask, source, []byte("{}"))
		return e
	}); err != nil {
		t.Fatal(err)
	}
	j := activeAssignment(t, s, parent, po)
	bad := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Title: "Independent", Body: "Work", Recipient: other}, {Type: "queue_work_item", Project: "alpha", Title: "Blocked", Body: "Work", Recipient: busy}}}
	if err := s.complete(j, bad, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&count); err != nil || count != 0 {
		t.Fatalf("batch applied: %d %v", count, err)
	}
	follow := followupClaim(t, s)
	if follow.Task != parent || !strings.Contains(follow.Request.Instructions, busy) || !strings.Contains(follow.Request.Instructions, "uncertain") {
		t.Fatalf("missing scoped correction: %q", follow.Request.Instructions)
	}
	if err := s.complete(follow, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Title: "Independent", Body: "Work", Recipient: other}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&count); err != nil || count != 1 {
		t.Fatalf("corrected dispatch: %d %v", count, err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id=? AND kind='work' AND status='uncertain'`, busy).Scan(&count); err != nil || count != 1 {
		t.Fatalf("uncertain job changed: %d %v", count, err)
	}
}
