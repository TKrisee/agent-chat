package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestUncertainEvidenceReview(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic, fence string
		want                    int
	}{
		{"attachment", "Native output named an unavailable or out-of-workspace attachment; inspect the result before any new run.", "", 202},
		{"timeout", "Native run exceeded its deadline; effects remain uncertain.", "", 202},
		{"forbidden action", "Native run exceeded its deadline; effects remain uncertain.", "action", 202},
		{"unrelated uncertain child", "Native run exceeded its deadline; effects remain uncertain.", "otherchild", 202},
		{"stop", "timeout", "stop", 409}, {"foreign evidence", "timeout", "foreign", 409}, {"other child job", "timeout", "other", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, parent, child, worker := parentReportFixture(t)
			defer s.Close()
			var po, work string
			if err := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='work'`, child).Scan(&work); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, parent); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE jobs SET status='uncertain',diagnostic=? WHERE id=?`, tc.diagnostic, work); err != nil {
				t.Fatal(err)
			}
			if tc.name == "attachment" {
				if _, err := s.db.Exec(`UPDATE jobs SET result=? WHERE id=?`, []byte(`{"text":"unvalidated","actions":[],"attachments":[{"path":"/outside/workspace/log","name":"log","media_type":"text/plain"}]}`), work); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec(`UPDATE tasks SET status='blocked',owner_id=? WHERE id=?`, worker, child); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, parent); err != nil {
				t.Fatal(err)
			}
			origin, evidence := newID(), newID()
			if err := s.write(func(tx *sql.Tx) error {
				if err := addMessage(tx, origin, operator, root, "operator", "Observed evidence", "", ""); err != nil {
					return err
				}
				if err := addMessage(tx, evidence, root, po, "root", "Operator observation", "alpha", ""); err != nil {
					return err
				}
				_, err := tx.Exec(`INSERT INTO root_evidence_handoffs(message_id,source_id,project_id) VALUES(?,?,'alpha')`, evidence, origin)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if tc.fence == "stop" {
				_, _ = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
			}
			if tc.fence == "foreign" {
				evidence = newID()
			}
			if tc.fence == "other" {
				_, _ = s.db.Exec(`UPDATE jobs SET status='running' WHERE task_id=? AND kind='review'`, child)
			}
			if tc.fence == "otherchild" {
				other := newID()
				if _, err := s.db.Exec(`INSERT INTO tasks VALUES(?,'alpha','other','blocked',?)`, other, worker); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, other); err != nil {
					t.Fatal(err)
				}
				otherSource := newID()
				if err := s.write(func(tx *sql.Tx) error { return addMessage(tx, otherSource, po, worker, "po", "other", "alpha", other) }); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,?,?,'work','uncertain',request,0 FROM jobs WHERE id=?`, newID(), other, otherSource, work); err != nil {
					t.Fatal(err)
				}
			}
			id := newID()
			form := url.Values{"id": {id}, "child": {child}, "job": {work}, "evidence": {evidence}}
			request := func() int {
				r := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.SetPathValue("id", parent)
				w := httptest.NewRecorder()
				s.reviewUncertainEvidence(w, r)
				return w.Code
			}
			if got := request(); got != tc.want {
				t.Fatalf("status=%d", got)
			}
			if tc.want != 202 {
				return
			}
			if got := request(); got != 202 {
				t.Fatalf("retry=%d", got)
			}
			form.Set("id", newID())
			if got := request(); got != 409 {
				t.Fatalf("duplicate job status=%d", got)
			}
			form.Set("id", id)
			claimed, err := s.claim(nil)
			if err != nil || claimed == nil {
				t.Fatalf("claim: %v", err)
			}
			j := *claimed
			if j.Kind != "po_uncertain_evidence" || len(j.Request.Context) != 1 || !strings.Contains(j.Request.Context[0].Text, "not worker output") {
				t.Fatalf("unexpected assessment context")
			}
			result := runtimeapi.Result{Text: "Evidence reviewed; worker effects remain uncertain."}
			if tc.fence == "action" {
				result.Actions = []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "New", Body: "New"}}
			}
			if err := s.complete(j, result, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var status string
			var holds, assessments int
			if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, work).Scan(&status); err != nil {
				t.Fatal(err)
			}
			_ = s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, parent).Scan(&holds)
			_ = s.db.QueryRow(`SELECT count(*) FROM uncertain_evidence_reviews WHERE source_id=? AND assessment_id IS NOT NULL`, id).Scan(&assessments)
			wantAssessments := 1
			if tc.fence == "action" {
				wantAssessments = 0
			}
			if status != "uncertain" || holds != 1 || assessments != wantAssessments {
				t.Fatalf("status=%s holds=%d assessments=%d", status, holds, assessments)
			}
		})
	}
}
