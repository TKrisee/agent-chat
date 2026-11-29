package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParentAttachmentCorrectionUsesExactRootFeedbackWithoutReplay(t *testing.T) {
	for _, mode := range []string{"valid", "dispatch", "goal_changed", "foreign_feedback", "stopped", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			s, parent, _, worker := parentReportFixture(t)
			defer s.Close()
			installReviewInspector(t, s)
			var po, failed string
			if err := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='alpha'`).Scan(&po); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='po_followup' ORDER BY rowid DESC LIMIT 1`, parent).Scan(&failed); err != nil {
				t.Fatal(err)
			}
			evidence, origin, sibling := newID(), newID(), ""
			err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`DELETE FROM scope_draft_confirmations WHERE task_id=?`, parent); e != nil {
					return e
				}
				if _, e := tx.Exec(`DELETE FROM jobs WHERE task_id=? AND kind='scope_review' AND status='uncertain'`, parent); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO project_goals(project_id,objective,status) VALUES('alpha','Fixture goal','active')`); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO project_goal_revisions(project_id,revision) VALUES('alpha',?)`, newID()); e != nil {
					return e
				}
				if e := addMessage(tx, origin, operator, root, "operator", "Fixture feedback request", "", ""); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, parent, origin); e != nil {
					return e
				}
				if e := addMessage(tx, evidence, root, po, "root", "Exact authorized revision feedback.", "alpha", ""); e != nil {
					return e
				}
				if mode != "foreign_feedback" {
					if _, e := tx.Exec(`INSERT INTO root_evidence_handoffs(message_id,source_id,project_id) VALUES(?,?,'alpha')`, evidence, origin); e != nil {
						return e
					}
				}
				payload := `{"text":"review","actions":[{"type":"hold_task","project":"alpha","title":"Review","body":"Await review","recipient":"root"}],"attachments":[{"path":"/tmp/outside.png","name":"outside.png","media_type":"image/png"}]}`
				if _, e := tx.Exec(`UPDATE jobs SET diagnostic=?,result=?,request=? WHERE id=?`, `invalid runtime result: attachment "outside.png": path is outside the workspace`, []byte(payload), []byte(`{"workspace":"/tmp/fixture-workspace"}`), failed); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO job_timing(job_id,enqueued_at,settled_at) VALUES(?,1,1) ON CONFLICT(job_id) DO UPDATE SET settled_at=1`, failed); e != nil {
					return e
				}
				if mode == "goal_changed" {
					child, source := newID(), newID()
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Independent sibling','queued',?)`, child, worker); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, child); e != nil {
						return e
					}
					if e := addMessage(tx, source, po, worker, "po", "Independent authorized work.", "alpha", child); e != nil {
						return e
					}
					a, e := getAgent(tx, worker)
					if e != nil {
						return e
					}
					if e = s.enqueue(tx, a, "alpha", child, source, "work", "Independent authorized work."); e != nil {
						return e
					}
					if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='work'`, source).Scan(&sibling); e != nil {
						return e
					}
				}
				if mode == "stopped" {
					_, e := tx.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`)
					return e
				}
				if mode == "uncertain" {
					_, e := tx.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, failed)
					return e
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{"id": {newID()}, "job": {failed}, "evidence": {evidence}}
			req := httptest.NewRequest("POST", "/api/tasks/"+parent+"/recover-po-attachment", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetPathValue("id", parent)
			w := httptest.NewRecorder()
			s.recoverParentAttachment(w, req)
			if mode != "valid" && mode != "dispatch" && mode != "goal_changed" {
				if w.Code != 409 {
					t.Fatalf("%s: status %d", mode, w.Code)
				}
				return
			}
			if w.Code != 202 {
				var timing int
				_ = s.db.QueryRow(`SELECT count(*) FROM job_timing WHERE job_id=? AND settled_at IS NOT NULL`, failed).Scan(&timing)
				t.Logf("settled timing rows=%d", timing)
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			var blockedStatus string
			if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&blockedStatus); err != nil || blockedStatus != "blocked" {
				t.Fatalf("parent changed before claim: %q %v", blockedStatus, err)
			}
			retry := func(v url.Values) int {
				q := httptest.NewRequest("POST", "/api/tasks/"+parent+"/recover-po-attachment", strings.NewReader(v.Encode()))
				q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				q.SetPathValue("id", parent)
				out := httptest.NewRecorder()
				s.recoverParentAttachment(out, q)
				return out.Code
			}
			if status := retry(form); status != 202 {
				t.Fatalf("idempotent retry %d", status)
			}
			different := url.Values{"id": {newID()}, "job": {failed}, "evidence": {evidence}}
			if status := retry(different); status != 409 {
				t.Fatalf("duplicate failure recovery %d", status)
			}
			var holds int
			if err := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=?`, parent).Scan(&holds); err != nil || holds != 0 {
				t.Fatalf("old hold replayed: %d %v", holds, err)
			}
			j, err := s.claim(map[string]bool{worker: true})
			if err != nil || j == nil {
				t.Fatalf("correction claim: %v", err)
			}
			if j.Kind != "po_followup" || j.Task != parent || j.Agent != po {
				t.Fatalf("wrong correction %s", j.Kind)
			}
			if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&blockedStatus); err != nil || blockedStatus != "blocked" {
				t.Fatalf("parent changed on claim: %q %v", blockedStatus, err)
			}
			var feedback bool
			for _, m := range j.Request.Context {
				if m.ID == evidence && m.Text == "Exact authorized revision feedback." {
					feedback = true
				}
				if strings.Contains(m.Text, "/tmp/outside.png") {
					t.Fatal("rejected attachment path leaked")
				}
			}
			if !feedback {
				t.Fatal("selected Root feedback missing")
			}
			if strings.Contains(j.Request.Instructions, "/tmp/outside.png") {
				t.Fatal("rejected path replayed")
			}
			if mode == "goal_changed" {
				var before, after int
				if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&before); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
				if err := s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: "Worker", Title: "New", Body: "Unapproved"}}}, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&after); err != nil || after != before {
					t.Fatalf("goal change created child %d → %d: %v", before, after, err)
				}
				var status, diagnostic string
				if err := s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil || status != "completed" || diagnostic == "" {
					t.Fatalf("goal change status=%s diagnostic=%q: %v", status, diagnostic, err)
				}
				var parentStatus string
				if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&parentStatus); err != nil || parentStatus != "blocked" {
					t.Fatalf("parent %s: %v", parentStatus, err)
				}
				independent, err := s.claim(map[string]bool{po: true, root: true})
				if err != nil || independent == nil || independent.ID != sibling {
					t.Fatalf("independent sibling not runnable: %+v %v", independent, err)
				}
				return
			}
			if mode == "dispatch" {
				var before, after int
				if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&before); err != nil {
					t.Fatal(err)
				}
				if err := s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Independent fixture", Body: "Read authorized fixture."}}}, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, parent).Scan(&after); err != nil || after != before+1 {
					t.Fatalf("fresh child %d → %d: %v", before, after, err)
				}
				if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&blockedStatus); err != nil || blockedStatus != "assigned" {
					t.Fatalf("parent not reopened with action: %q %v", blockedStatus, err)
				}
				return
			}
			if err := s.complete(*j, runtimeapi.Result{Text: "Review the exact feedback."}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, parent).Scan(&blockedStatus); err != nil || blockedStatus != "blocked" {
				t.Fatalf("text-only correction reopened parent: %q %v", blockedStatus, err)
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=?`, parent).Scan(&holds); err != nil || holds != 0 {
				t.Fatalf("rejected hold applied after correction: %d %v", holds, err)
			}
		})
	}
}
