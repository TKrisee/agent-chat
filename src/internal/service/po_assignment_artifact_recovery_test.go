package service

import (
	"database/sql"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestArtifactRequestReplacementIsExactAndOnce(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() {
		if err := f.s.Close(); err != nil {
			t.Errorf("close service: %v", err)
		}
	})
	source, jobID, assignment := newID(), newID(), newID()
	err := f.s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, source, operator, f.po, "operator", "Evidence needed", "", ""); err != nil {
			return err
		}
		if err := addMessage(tx, assignment, root, f.po, "root", "Plan fixture", "alpha", f.task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'assignment','completed',?,0)`, jobID, f.po, f.task, assignment, []byte("{}")); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,'alpha')`, jobID, f.task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason) VALUES(?,0,'item',0,?,'blocked','missing evidence')`, jobID, "fixture")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	j := job{ID: jobID, Agent: f.po, Project: "alpha", Task: f.task, Request: runtimeapi.Request{InitialProjectPlan: true, ArtifactRecovery: true, Context: []runtimeapi.Message{{ID: source}}}}
	action := runtimeapi.Action{Type: "request_artifact", Project: "alpha", ReplyTo: source, PlanKey: "item", Body: "Please replace the missing evidence."}
	var request string
	err = f.s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		if e = f.s.applyAssignmentArtifactRequest(tx, j, po, action); e != nil {
			return e
		}
		return tx.QueryRow(`SELECT request_message_id FROM po_artifact_requests WHERE plan_job_id=?`, jobID).Scan(&request)
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := newID()
	err = f.s.write(func(tx *sql.Tx) error {
		wrong := newID()
		if e := addMessage(tx, wrong, root, f.po, "root", "Wrong sender", "alpha", f.task); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, wrong, request); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,?,?)`, newID(), wrong, "fixture.txt", "text/plain", []byte("fixture")); e != nil {
			return e
		}
		if ok, e := f.s.recordArtifactReplacement(tx, wrong); e != nil || ok {
			t.Fatalf("wrong sender accepted: %v %v", ok, e)
		}
		if e := addMessage(tx, answer, operator, f.po, "operator", "Replacement", "", ""); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, answer, request); e != nil {
			return e
		}
		if ok, e := f.s.recordArtifactReplacement(tx, answer); e != nil || ok {
			t.Fatalf("empty replacement accepted: %v %v", ok, e)
		}
		if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,?,?)`, newID(), answer, "fixture.txt", "text/plain", []byte("fixture")); e != nil {
			return e
		}
		ok, e := f.s.recordArtifactReplacement(tx, answer)
		if e != nil {
			return e
		}
		if !ok {
			t.Error("matching replacement not recorded")
		}
		ok, e = f.s.recordArtifactReplacement(tx, answer)
		if e != nil {
			return e
		}
		if ok {
			t.Error("replacement recorded twice")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestArtifactRequestQueuesOnlyOriginalWorker(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() {
		if err := f.s.Close(); err != nil {
			t.Errorf("close service: %v", err)
		}
	})
	source, oldChild, oldInput, oldJob, planJob, assignment := newID(), newID(), newID(), newID(), newID(), newID()
	err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Prior','completed',?)`, oldChild, f.po); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, oldChild); e != nil {
			return e
		}
		if e := addMessage(tx, oldInput, f.po, f.worker, "po", "Prior work", "alpha", oldChild); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed',?,0)`, oldJob, f.worker, oldChild, oldInput, []byte("{}")); e != nil {
			return e
		}
		if e := addMessage(tx, source, f.worker, f.po, "worker", "Prior evidence", "alpha", oldChild); e != nil {
			return e
		}
		if e := addMessage(tx, assignment, root, f.po, "root", "Plan fixture", "alpha", f.task); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'assignment','completed',?,0)`, planJob, f.po, f.task, assignment, []byte("{}")); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,'alpha')`, planJob, f.task); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason) VALUES(?,0,'item',0,?,'blocked','missing')`, planJob, "fixture")
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	j := job{ID: planJob, Agent: f.po, Project: "alpha", Task: f.task, Source: assignment, Kind: "assignment", Request: runtimeapi.Request{InitialProjectPlan: true, ArtifactRecovery: true, Context: []runtimeapi.Message{{ID: source}}}}
	err = f.s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		if e = f.s.applyAssignmentArtifactRequest(tx, j, po, runtimeapi.Action{Type: "request_artifact", Project: "alpha", ReplyTo: source, PlanKey: "item", Body: "Please supply the evidence."}); e != nil {
			return e
		}
		var count int
		e = tx.QueryRow(`SELECT count(*) FROM po_artifact_requests r JOIN jobs w ON w.task_id=r.sender_child_task_id AND w.agent_id=r.original_sender AND w.kind='work' AND w.status='pending' WHERE r.plan_job_id=?`, planJob).Scan(&count)
		if e == nil && count != 1 {
			t.Errorf("expected one sender job, got %d", count)
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
}
