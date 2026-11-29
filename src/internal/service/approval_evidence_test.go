package service

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestApprovalEvidenceRequiresPinnedReviewedDirectChild(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	child, input, receipt, attachment, work, review := newID(), newID(), newID(), newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'alpha','child','completed',?)`, child, po); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO po_work_items(parent_task_id,child_task_id) VALUES(?,?)`, parent, child); e != nil {
			return e
		}
		if e := addMessage(tx, input, po, worker, "po", "assignment", "alpha", child); e != nil {
			return e
		}
		if e := addMessage(tx, receipt, worker, po, "worker", "candidate", "alpha", child); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,?,?,?)`, attachment, receipt, "Canonical concept", "image/png", []byte("bytes")); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'work','completed',?,0)`, work, worker, "alpha", child, input, []byte("{}")); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'review','completed',?,0)`, review, po, "alpha", child, receipt, []byte("{}"))
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		a, e := getAgent(tx, po)
		if e != nil {
			return e
		}
		messages, e := s.runtimeContext(tx, a, "alpha", parent, "", "assignment")
		if e != nil {
			return e
		}
		for _, m := range messages {
			if m.ID == receipt {
				for _, ref := range m.Attachments {
					if ref.ID == attachment {
						return nil
					}
				}
			}
		}
		return fmt.Errorf("eligible child receipt missing from parent context")
	}); err != nil {
		t.Fatal(err)
	}
	ref := runtimeapi.AttachmentRef{ID: attachment, Path: filepath.Join(s.dir, "attachments", attachment), Name: "Canonical concept", MediaType: "image/png"}
	j := job{Agent: po, Project: "alpha", Task: parent, Kind: "po_followup", Request: runtimeapi.Request{Role: "po", Context: []runtimeapi.Message{{ID: receipt, Attachments: []runtimeapi.AttachmentRef{ref}}}}}
	result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Title: "Choose concept", Body: "Choose A or B"}}, Attachments: []runtimeapi.Attachment{{Path: ref.Path, Name: "Friendly filename.png", MediaType: "image/png"}}}
	ids, err := s.approvalAttachmentIDs(s.db, j, result)
	if err != nil || len(ids) != 1 || ids[0] != attachment {
		t.Fatalf("valid evidence ids=%v err=%v", ids, err)
	}
	uploads, err := s.uploadAttachments(s.db, j, result)
	if err != nil || len(uploads) != 0 {
		t.Fatalf("uploads=%v err=%v", uploads, err)
	}
	applying := activeAssignment(t, s, parent, po)
	applying.Request.Context = j.Request.Context
	if err = s.finish(applying, result); err != nil {
		t.Fatal(err)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range state.Messages {
		if m.ApprovalID != "" && len(m.Attachments) == 1 && m.Attachments[0].ID == attachment && m.Attachments[0].Name == ref.Name {
			found = true
		}
	}
	if !found {
		t.Fatal("operator approval card missing canonical evidence")
	}
	var blobs int
	if err = s.db.QueryRow(`SELECT count(*) FROM attachments WHERE id=?`, attachment).Scan(&blobs); err != nil || blobs != 1 {
		t.Fatalf("evidence duplicated: %d %v", blobs, err)
	}
	other := j
	other.Task = newID()
	if _, err = s.approvalAttachmentIDs(s.db, other, result); err == nil {
		t.Fatal("foreign parent accepted")
	}
	wrong := result
	wrong.Attachments = []runtimeapi.Attachment{{Path: ref.Path, Name: "alias", MediaType: "image/jpeg"}}
	if _, err = s.approvalAttachmentIDs(s.db, j, wrong); err == nil {
		t.Fatal("wrong MIME accepted")
	}
	unpinned := j
	unpinned.Request.Context = nil
	if _, err = s.approvalAttachmentIDs(s.db, unpinned, result); err == nil {
		t.Fatal("unshown receipt accepted")
	}
	if err = s.write(func(tx *sql.Tx) error {
		later := newID()
		if e := addMessage(tx, later, po, worker, "po", "new attempt", "alpha", child); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'work','completed',?,0)`, newID(), worker, "alpha", child, later, []byte("{}")); e != nil {
			return e
		}
		if _, e := tx.Exec(`DELETE FROM jobs WHERE id=?`, review); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'review','completed',?,0)`, review, po, "alpha", child, receipt, []byte("{}"))
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.approvalAttachmentIDs(s.db, j, result); err == nil {
		t.Fatal("ambiguous superseding work accepted")
	}
	if _, err = s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND kind='work' AND id<>?`, child, work); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, work); err != nil {
		t.Fatal(err)
	}
	if _, err = s.approvalAttachmentIDs(s.db, j, result); err == nil {
		t.Fatal("uncertain work accepted")
	}
}
