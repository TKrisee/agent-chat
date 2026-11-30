package service

import (
	"database/sql"
	"net/http/httptest"
	"testing"
)

func scopeFixture(t *testing.T) (*Service, string, string) {
	t.Helper()
	s := openTest(t, t.TempDir())
	po, task, origin, assessment, draft := newID(), newID(), newID(), newID(), newID()
	err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO projects VALUES('alpha','Alpha',?,'/tmp',0)", po); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents VALUES(?,?,'po','alpha','model','medium')", po, "PO"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','draft','assigned',?)", task, po); err != nil {
			return err
		}
		if err := addMessage(tx, origin, operator, root, "user", "original", "alpha", task); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO task_origins VALUES(?,?)", task, origin); err != nil {
			return err
		}
		if err := addMessage(tx, assessment, po, root, "po", "assessment", "alpha", task); err != nil {
			return err
		}
		if err := addMessage(tx, draft, root, po, "root", "draft", "alpha", task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'scope_review','completed',?,0)`, newID(), po, task, draft, []byte("{}")); err != nil {
			return err
		}
		a, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.enqueue(tx, a, "alpha", task, assessment, "scope_decision", "finalize")
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, task, po
}
func claimScope(t *testing.T, s *Service) job {
	t.Helper()
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := s.disposition(j.ID, "submitted", "", 0); err != nil {
		t.Fatal(err)
	}
	return *j
}
func TestLegacyScopeJobsRetireWithoutExecutionOrRetry(t *testing.T) {
	for _, prior := range []string{"pending", "submitted", "running"} {
		t.Run(prior, func(t *testing.T) {
			s, task, _ := scopeFixture(t)
			defer s.Close()
			if _, err := s.db.Exec(`UPDATE jobs SET status=? WHERE task_id=? AND kind='scope_decision'`, prior, task); err != nil {
				t.Fatal(err)
			}
			selected, err := s.claim(nil)
			if err != nil || selected != nil {
				t.Fatalf("legacy claim=%+v err=%v", selected, err)
			}
			var status, diagnostic string
			var n int
			if err = s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE task_id=? AND kind='scope_decision'`, task).Scan(&status, &diagnostic); err != nil {
				t.Fatal(err)
			}
			want := "uncertain"
			if prior == "pending" {
				want = "completed"
			}
			if status != want || diagnostic == "" {
				t.Fatalf("status=%s diagnostic=%q", status, diagnostic)
			}
			if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind IN ('scope_review','scope_decision')`, task).Scan(&n); err != nil || n != 2 {
				t.Fatalf("legacy count=%d err=%v", n, err)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/api/tasks/"+task+"/retry-handoff", nil)
			s.Handler(nil).ServeHTTP(w, r)
			if w.Code != 404 {
				t.Fatalf("retired route=%d", w.Code)
			}
			view, err := s.state()
			if err != nil {
				t.Fatal(err)
			}
			if len(view.Tasks) != 1 || view.Tasks[0].RetryHandoffEligible {
				t.Fatal("legacy retry advertised")
			}
		})
	}
}
