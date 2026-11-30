package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestCarryWorkerReferencesPreservesOriginalGrant(t *testing.T) {
	s, parent, poID, workerID := continuationFixture(t)
	defer s.Close()
	group, attachment, child, source, targetChild, target, oldJob := newID(), newID(), newID(), newID(), newID(), newID(), newID()
	payload := []byte("synthetic authorized input")
	var authorizer string
	err := s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, poID)
		if e != nil {
			return e
		}
		if e = addMessage(tx, group, operator, groupPrefix+"alpha", "operator", "reference", "alpha", ""); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, attachment, group, "input.txt", payload); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','old','completed',?),(?,'alpha','next','queued',?)`, child, workerID, targetChild, workerID); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_work_items(parent_task_id,child_task_id) VALUES(?,?),(?,?)`, parent, child, parent, targetChild); e != nil {
			return e
		}
		if e = addMessage(tx, source, poID, workerID, "po", "old", "alpha", child); e != nil {
			return e
		}
		if e = addMessage(tx, target, poID, workerID, "po", "next", "alpha", targetChild); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&authorizer); e != nil {
			return e
		}
		req := runtimeapi.Request{ReferenceSelection: true, Context: []runtimeapi.Message{{ID: group, Attachments: []runtimeapi.AttachmentRef{{ID: attachment}}}}}
		raw, e := json.Marshal(req)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=?,status='completed' WHERE id=?`, raw, authorizer); e != nil {
			return e
		}
		j := job{ID: authorizer, Project: "alpha", Task: parent, Kind: "assignment", Agent: poID, Request: req}
		if e = s.shareWorkerReferences(tx, j, po, source, []string{attachment}, true); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed','{}',0)`, oldJob, workerID, child, source); e != nil {
			return e
		}
		if e = s.carryWorkerReferences(tx, j, po, workerID, target, oldJob); e != nil {
			return e
		}
		a, e := getAgent(tx, workerID)
		if e != nil {
			return e
		}
		return s.enqueue(tx, a, "alpha", targetChild, target, "work", "next")
	})
	if err != nil {
		t.Fatal(err)
	}
	var request runtimeapi.Request
	raw, err := scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE source_id=? AND kind='work'`, target))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw.request, &request); err != nil {
		t.Fatal(err)
	}
	if err = s.prepareScratch(request.ID); err != nil {
		t.Fatal(err)
	}
	request.Scratch = filepath.Join(s.dir, "scratch", request.ID)
	if err = s.materialize(request); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(s.dir, "scratch", request.ID, "references", attachment))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("staged reference: %v", err)
	}
	if err = s.write(func(tx *sql.Tx) error { return s.verifyWorkerReferencesAtStart(tx, raw.job) }); err == nil {
		t.Fatal("unpopulated request unexpectedly passed start gate")
	}
	raw.Request = request
	if err = s.write(func(tx *sql.Tx) error { return s.verifyWorkerReferencesAtStart(tx, raw.job) }); err != nil {
		t.Fatalf("valid start gate: %v", err)
	}
	if _, err = s.db.Exec(`UPDATE attachments SET content=? WHERE id=?`, []byte("changed"), attachment); err != nil {
		t.Fatal(err)
	}
	if err = s.write(func(tx *sql.Tx) error { return s.verifyWorkerReferencesAtStart(tx, raw.job) }); err == nil {
		t.Fatal("changed source passed gate")
	}
}
