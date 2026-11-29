package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestWorkerReferencesScopeAndPrivateStage(t *testing.T) {
	s, task, poID, worker := continuationFixture(t)
	defer s.Close()
	groupMsg, privateMsg, groupID, privateID, child, source := newID(), newID(), newID(), newID(), newID(), newID()
	payload := []byte("approved synthetic reference")
	var request runtimeapi.Request
	err := s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, poID)
		if e != nil {
			return e
		}
		if e = addMessage(tx, groupMsg, operator, groupPrefix+"alpha", "operator", "group reference", "alpha", ""); e != nil {
			return e
		}
		if e = addMessage(tx, privateMsg, operator, root, "operator", "unrelated private", "", ""); e != nil {
			return e
		}
		for _, row := range []struct{ id, msg string }{{groupID, groupMsg}, {privateID, privateMsg}} {
			if _, e = tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, row.id, row.msg, "input.txt", payload); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','child','queued',?)`, child, worker); e != nil {
			return e
		}
		if e = addMessage(tx, source, poID, worker, "po", "Scoped work", "alpha", child); e != nil {
			return e
		}
		var poJob string
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, task).Scan(&poJob); e != nil {
			return e
		}
		j := job{ID: poJob, Project: "alpha", Task: task, Kind: "assignment", Agent: poID, Request: runtimeapi.Request{ReferenceSelection: true, Context: []runtimeapi.Message{{ID: groupMsg, Attachments: []runtimeapi.AttachmentRef{{ID: groupID}}}, {ID: privateMsg, Attachments: []runtimeapi.AttachmentRef{{ID: privateID}}}}}}
		if e = s.shareWorkerReferences(tx, j, po, source, []string{privateID}, true); e == nil {
			return fmt.Errorf("unrelated private input accepted")
		}
		if e = s.shareWorkerReferences(tx, j, po, source, []string{groupID}, true); e != nil {
			return e
		}
		if e = s.enqueue(tx, agent{ID: worker, Role: "worker", Project: "alpha", Model: "model", Effort: "medium"}, "alpha", child, source, "work", "Scoped work"); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE source_id=? AND kind='work'`, source))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw.request, &request); err != nil {
		t.Fatal(err)
	}
	if len(request.Context) == 0 {
		t.Fatal("missing context")
	}
	if err = s.prepareScratch(request.ID); err != nil {
		t.Fatal(err)
	}
	request.Scratch = filepath.Join(s.dir, "scratch", request.ID)
	if err = s.materialize(request); err != nil {
		t.Fatal(err)
	}
	path := workerReferencePath(s.dir, request.ID, groupID)
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("staged data: %v", err)
	}
	if err = s.materialize(request); err != nil {
		t.Fatalf("stable retry: %v", err)
	}
	if err = os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.materialize(request); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed staging accepted: %v", err)
	}
}

func TestWorkerReferencesAcceptScopedOperatorAndReviewedReceipt(t *testing.T) {
	s, parent, poID, worker := continuationFixture(t)
	defer s.Close()
	err := s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, poID)
		if e != nil {
			return e
		}
		operatorMsg, operatorID, child, workSource, workID, receipt, receiptID, reviewID, destination := newID(), newID(), newID(), newID(), newID(), newID(), newID(), newID(), newID()
		if e = addMessage(tx, operatorMsg, operator, poID, "operator", "current task input", "alpha", parent); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, operatorID, operatorMsg, "operator.txt", []byte("operator")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','completed child','completed',?)`, child, poID); e != nil {
			return e
		}
		if e = addMessage(tx, workSource, poID, worker, "po", "prior work", "alpha", child); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'work','completed',?,?,0)`, workID, worker, child, workSource, []byte("{}"), []byte("{}")); e != nil {
			return e
		}
		if e = addMessage(tx, receipt, worker, poID, "worker", "receipt", "alpha", child); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, receiptID, receipt, "receipt.txt", []byte("receipt")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','completed',?,0)`, reviewID, poID, child, receipt, []byte("{}")); e != nil {
			return e
		}
		if e = addMessage(tx, destination, poID, worker, "po", "selected work", "alpha", parent); e != nil {
			return e
		}
		var poJob string
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&poJob); e != nil {
			return e
		}
		j := job{ID: poJob, Project: "alpha", Task: parent, Agent: poID, Kind: "assignment", Request: runtimeapi.Request{ReferenceSelection: true, Context: []runtimeapi.Message{{ID: operatorMsg, Attachments: []runtimeapi.AttachmentRef{{ID: operatorID}}}}}}
		if e = s.shareWorkerReferences(tx, j, po, destination, []string{operatorID, receiptID}, true); e != nil {
			return e
		}
		var count int
		if e = tx.QueryRow(`SELECT count(*) FROM worker_reference_inputs WHERE source_id=?`, destination).Scan(&count); e != nil {
			return e
		}
		if count != 2 {
			return fmt.Errorf("got %d references", count)
		}
		if e = s.shareWorkerReferences(tx, j, po, destination, []string{receiptID, receiptID}, true); e == nil {
			return fmt.Errorf("duplicate IDs accepted")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
