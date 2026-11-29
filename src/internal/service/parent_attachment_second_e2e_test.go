package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSecondParentAttachmentCorrectionIsBoundedAndProgressOnly(t *testing.T) {
	for _, mode := range []string{"valid", "extra_action", "attachment", "stale_goal", "newer_work", "uncertain"} {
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
			evidence, origin := newID(), newID()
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
				if _, e := tx.Exec(`INSERT INTO root_evidence_handoffs(message_id,source_id,project_id) VALUES(?,?,'alpha')`, evidence, origin); e != nil {
					return e
				}
				payload := `{"text":"review","actions":[{"type":"hold_task","project":"alpha","title":"Review","body":"Await review","recipient":"root"}],"attachments":[{"path":"/tmp/outside.png","name":"outside.png","media_type":"image/png"}]}`
				if _, e := tx.Exec(`UPDATE jobs SET diagnostic=?,result=?,request=? WHERE id=?`, `invalid runtime result: attachment "outside.png": path is outside the workspace`, []byte(payload), []byte(`{"workspace":"/tmp/fixture-workspace"}`), failed); e != nil {
					return e
				}
				_, e := tx.Exec(`INSERT INTO job_timing(job_id,enqueued_at,settled_at) VALUES(?,1,1) ON CONFLICT(job_id) DO UPDATE SET settled_at=1`, failed)
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			post := func(path string, values url.Values) int {
				r := httptest.NewRequest("POST", "/api/tasks/"+parent+"/"+path, strings.NewReader(values.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.SetPathValue("id", parent)
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, r)
				return w.Code
			}
			firstID := newID()
			if status := post("recover-po-attachment", url.Values{"id": {firstID}, "job": {failed}, "evidence": {evidence}}); status != 202 {
				t.Fatalf("first status %d", status)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil {
				t.Fatalf("first claim: %v", err)
			}
			if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Recipient: root, Body: "Fixture progress only."}}, Attachments: []runtimeapi.Attachment{}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "extra_action":
				if _, err = s.db.Exec(`UPDATE jobs SET result=? WHERE id=?`, []byte(`{"text":"","actions":[{"type":"report_progress","project":"alpha","title":"","body":"Fixture progress only.","recipient":"root"},{"type":"post_group","project":"alpha","title":"","body":"extra","recipient":""}],"attachments":[]}`), j.ID); err != nil {
					t.Fatal(err)
				}
			case "attachment":
				if _, err = s.db.Exec(`UPDATE jobs SET result=? WHERE id=?`, []byte(`{"text":"","actions":[{"type":"report_progress","project":"alpha","title":"","body":"Fixture progress only.","recipient":"root"}],"attachments":[{"path":"/tmp/x","name":"x","media_type":"text/plain"}]}`), j.ID); err != nil {
					t.Fatal(err)
				}
			case "stale_goal":
				if _, err = s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
			case "uncertain":
				if _, err = s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, j.ID); err != nil {
					t.Fatal(err)
				}
			case "newer_work":
				child, source := newID(), newID()
				if err = s.write(func(tx *sql.Tx) error {
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','new child','queued',?)`, child, worker); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, child); e != nil {
						return e
					}
					if e := addMessage(tx, source, po, worker, "po", "new work", "alpha", child); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','pending',?,0)`, newID(), worker, child, source, []byte(`{}`))
					return e
				}); err != nil {
					t.Fatal(err)
				}
			}
			second := url.Values{"id": {newID()}, "job": {j.ID}, "evidence": {evidence}}
			status := post("recover-po-attachment-again", second)
			if mode != "valid" {
				if status != 409 {
					t.Fatalf("%s: status %d", mode, status)
				}
				return
			}
			if status != 202 {
				var settled sql.NullInt64
				var notes int
				_ = s.db.QueryRow(`SELECT settled_at FROM job_timing WHERE job_id=?`, j.ID).Scan(&settled)
				_ = s.db.QueryRow(`SELECT count(*) FROM po_explicit_progress x JOIN messages m ON m.id=x.message_id WHERE m.task_id=? AND m.sender=? AND m.recipient='root'`, parent, po).Scan(&notes)
				t.Logf("first settled=%v explicit notes=%d", settled, notes)
				var noteAt int64
				var body string
				var payload []byte
				_ = s.db.QueryRow(`SELECT m.at,m.text FROM po_explicit_progress x JOIN messages m ON m.id=x.message_id WHERE m.task_id=? AND m.sender=? ORDER BY m.seq DESC LIMIT 1`, parent, po).Scan(&noteAt, &body)
				_ = s.db.QueryRow(`SELECT result FROM jobs WHERE id=?`, j.ID).Scan(&payload)
				inspector, ok := s.runtimeSetup().(runtimeapi.StrictProgressOnlyInspector)
				t.Logf("note_at=%d inspector=%v strict=%v", noteAt, ok, ok && inspector.IsStrictProgressOnly(context.Background(), payload, "alpha", body))
				t.Fatalf("second status %d", status)
			}
			if status = post("recover-po-attachment-again", second); status != 202 {
				t.Fatalf("same ID retry %d", status)
			}
			other := url.Values{"id": {newID()}, "job": {j.ID}, "evidence": {evidence}}
			if status = post("recover-po-attachment-again", other); status != 409 {
				t.Fatalf("duplicate ID %d", status)
			}
			next, err := s.claim(nil)
			if err == nil && next != nil && next.Kind == "po_evidence" {
				if err = s.complete(*next, runtimeapi.Result{Text: "Evidence noted.", Attachments: []runtimeapi.Attachment{}}, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				next, err = s.claim(nil)
			}
			if err != nil || next == nil || next.Task != parent {
				t.Fatalf("second claim: %+v %v", next, err)
			}
			var found bool
			for _, m := range next.Request.Context {
				if m.ID == evidence {
					found = true
				}
				if strings.Contains(m.Text, "/tmp/outside.png") {
					t.Fatal("old path replayed")
				}
			}
			if !found {
				t.Fatal("exact feedback missing")
			}
			if err = s.complete(*next, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Revision", Body: "Review exact feedback."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = s.db.QueryRow(`SELECT count(*) FROM po_work_items i JOIN tasks t ON t.id=i.child_task_id WHERE i.parent_task_id=? AND t.title='Revision'`, parent).Scan(&n); err != nil || n != 1 {
				t.Fatalf("revision children=%d %v", n, err)
			}
		})
	}
}
