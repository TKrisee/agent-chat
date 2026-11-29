package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestApprovalEvidenceDeliveryIsAtomicAndIdempotent(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	approval, receipt, attachment := newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, receipt, po, po, "po", "private receipt", "alpha", task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,?,?,?)`, attachment, receipt, "canonical.png", "image/png", []byte("evidence")); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,?,?,?,?,?,?)`, approval, "alpha", task, po, "Choose", "Choose A or B", "pending"); err != nil {
			return err
		}
		return deliverApprovalWithAttachments(tx, approval, "alpha", task, "Choose", "Choose A or B", []string{attachment, attachment})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		return deliverApprovalWithAttachments(tx, approval, "alpha", task, "Choose", "Choose A or B", []string{attachment})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.write(deliverPendingApprovals); err != nil {
		t.Fatal(err)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range state.Messages {
		if m.ApprovalID == approval {
			if m.Sender != root || m.Recipient != operator || len(m.Attachments) != 1 || m.Attachments[0].ID != attachment || m.Attachments[0].Name != "canonical.png" {
				t.Fatalf("bad approval evidence: %+v", m)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("approval delivery absent from state")
	}
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/attachments/"+attachment, nil))
	if w.Code != http.StatusOK || w.Body.String() != "evidence" {
		t.Fatalf("operator attachment retrieval: status=%d body=%q", w.Code, w.Body.String())
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM attachment_shares WHERE attachment_id=?`, attachment).Scan(&count); err != nil || count != 1 {
		t.Fatalf("shares=%d err=%v", count, err)
	}
	bad := newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,?,?,?,?,?,?)`, bad, "alpha", task, po, "Bad", "Bad", "pending"); err != nil {
			return err
		}
		return deliverApprovalWithAttachments(tx, bad, "alpha", task, "Bad", "Bad", []string{newID()})
	}); err == nil {
		t.Fatal("missing attachment must roll back approval delivery")
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM approvals WHERE id=?`, bad).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed approval persisted: %d %v", count, err)
	}
}
