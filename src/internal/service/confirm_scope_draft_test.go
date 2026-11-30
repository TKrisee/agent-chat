package service

import (
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func uncertainScopeDraftFixture(t *testing.T) (*Service, string, string, string, string) {
	t.Helper()
	s := openTest(t, t.TempDir())
	po, task, origin, draft, review := newID(), newID(), newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO projects VALUES('alpha','Alpha',?,'/tmp',0)", po); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents VALUES(?, 'PO','po','alpha','model','medium')", po); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','draft','blocked',?)", task, po); err != nil {
			return err
		}
		if err := addMessage(tx, origin, operator, root, "operator", "Original request", "alpha", task); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO task_origins VALUES(?,?)", task, origin); err != nil {
			return err
		}
		if err := addMessage(tx, draft, root, po, "root", "Original Root draft", "alpha", task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at) VALUES(?,?,'alpha',?,?,'scope_review','uncertain',?,'Native output contained an action outside the recorded role; inspect the result before any new run.',0)`, review, po, task, draft, []byte("{}"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s, task, po, draft, review
}

func confirmScopeDraft(t *testing.T, s *Service, task, id, review, draft, confirmation string) int {
	t.Helper()
	v := url.Values{"id": {id}, "review_job_id": {review}, "draft_message_id": {draft}, "confirm": {confirmation}}
	r := httptest.NewRequest("POST", "/api/tasks/"+task+"/confirm-scope-draft", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, r)
	return w.Code
}

func TestHistoricalScopeDraftRemainsUncertainAndCannotRetry(t *testing.T) {
	s, task, _, draft, review := uncertainScopeDraftFixture(t)
	defer s.Close()
	if code := confirmScopeDraft(t, s, task, newID(), review, draft, "effects-unknown"); code != 404 {
		t.Fatalf("retired endpoint=%d", code)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, j := range state.Jobs {
		if j.ID == review {
			found = true
			if j.Status != "uncertain" || j.Superseded {
				t.Fatalf("changed history: %+v", j)
			}
		}
	}
	if !found {
		t.Fatal("historical uncertain job missing")
	}
	var n int
	if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='assignment'`, task).Scan(&n); err != nil || n != 0 {
		t.Fatalf("new assignments=%d %v", n, err)
	}
}
