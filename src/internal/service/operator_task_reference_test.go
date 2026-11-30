package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestOperatorTaskReferenceExactScope(t *testing.T) {
	s, parent, poID, worker := continuationFixture(t)
	defer s.Close()
	origin, otherOrigin, attachment, foreign, grant := newID(), newID(), newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if e := addMessage(tx, origin, operator, root, "operator", "private source", "", ""); e != nil {
			return e
		}
		if e := addMessage(tx, otherOrigin, root, operator, "root", "foreign source", "", ""); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?),(?,?,?,'text/plain',?)`, attachment, origin, "selected", []byte("selected bytes"), foreign, otherOrigin, "foreign", []byte("foreign"))
		return e
	}); err != nil {
		t.Fatal(err)
	}
	post := func(id, aid, tid string) int {
		form := url.Values{"id": {id}, "attachment": {aid}}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.SetPathValue("id", tid)
		w := httptest.NewRecorder()
		s.shareOperatorTaskReference(w, r)
		return w.Code
	}
	if got := post(grant, attachment, parent); got != http.StatusAccepted {
		t.Fatalf("share %d", got)
	}
	if got := post(grant, attachment, parent); got != http.StatusAccepted {
		t.Fatalf("idempotent share %d", got)
	}
	if got := post(newID(), foreign, parent); got < 400 {
		t.Fatalf("foreign share %d", got)
	}
	if got := post(newID(), attachment, newID()); got < 400 {
		t.Fatalf("foreign task %d", got)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM attachment_shares WHERE message_id=?`, grant).Scan(&count); err != nil || count != 1 {
		t.Fatalf("shares %d: %v", count, err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, poID)
		if e != nil {
			return e
		}
		child, source := newID(), newID()
		if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','reference test','queued',?)`, child, worker); e != nil {
			return e
		}
		if e = addMessage(tx, source, poID, worker, "po", "work", "alpha", child); e != nil {
			return e
		}
		var jid string
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&jid); e != nil {
			return e
		}
		j := job{ID: jid, Project: "alpha", Task: parent, Kind: "assignment", Agent: poID, Request: runtimeapi.Request{ReferenceSelection: true, Context: []runtimeapi.Message{{ID: grant, Attachments: []runtimeapi.AttachmentRef{{ID: attachment}}}}}}
		if e = s.shareWorkerReferences(tx, j, po, source, []string{foreign}, false); e == nil {
			t.Fatal("unselected foreign attachment admitted")
		}
		return s.shareWorkerReferences(tx, j, po, source, []string{attachment}, true)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)`, origin, poID, poID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO project_team_retired(kind,id,reset_id) VALUES('task',?,?)`, parent, origin); err != nil {
		t.Fatal(err)
	}
	if got := post(newID(), attachment, parent); got < 400 {
		t.Fatalf("retired task share %d", got)
	}
}
