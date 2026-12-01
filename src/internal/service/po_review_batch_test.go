package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type batchNoLaunch struct{}

func (batchNoLaunch) Error() string           { return "verified no launch" }
func (batchNoLaunch) PermanentNoLaunch() bool { return true }

func TestReviewBatchClaimsAndCommitsEachReceipt(t *testing.T) {
	for _, mode := range []string{"complete", "persistent", "partial", "invalid-child", "hold", "approval", "singleton", "private", "private-after-claim", "recovered-receipt", "different-model", "different-parent", "receipt-file", "parent-hold", "active-leader", "foreign", "stopped", "unknown", "no-launch"} {
		t.Run(mode, func(t *testing.T) {
			s, first, parent, worker, other := childReviewFixture(t)
			defer s.Close()
			if _, err := s.db.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, first.ID); err != nil {
				t.Fatal(err)
			}
			workspace := s.workspace("alpha")
			if mode == "persistent" {
				if err := s.write(func(tx *sql.Tx) error {
					a, e := getAgent(tx, first.Agent)
					if e != nil {
						return e
					}
					var bound bool
					workspace, bound, e = s.bindPersistentWorkspace(tx, a, "alpha", first.ID)
					if e == nil && !bound {
						return errors.New("missing persistent binding")
					}
					return e
				}); err != nil {
					t.Fatal(err)
				}
			}
			makeRequest := func(id, task, receipt string) []byte {
				raw, err := json.Marshal(runtimeapi.Request{ID: id, AgentID: first.Agent, Role: "po", ProjectID: "alpha", TaskID: task, Kind: "review", Workspace: workspace, Instructions: "Review exact receipt", Context: []runtimeapi.Message{{ID: receipt, Role: "worker", Text: "Receipt"}}})
				if err != nil {
					t.Fatal(err)
				}
				if mode == "singleton" && id == first.ID {
					var req runtimeapi.Request
					if err = json.Unmarshal(raw, &req); err != nil {
						t.Fatal(err)
					}
					req.Context[0].Attachments = []runtimeapi.AttachmentRef{{ID: "file", Name: "evidence", MediaType: "text/plain", Path: "/managed/file"}}
					raw, err = json.Marshal(req)
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode == "different-model" && id != first.ID {
					var req runtimeapi.Request
					if err = json.Unmarshal(raw, &req); err != nil {
						t.Fatal(err)
					}
					req.Model = "different"
					raw, err = json.Marshal(req)
					if err != nil {
						t.Fatal(err)
					}
				}
				return raw
			}
			if _, err := s.db.Exec(`UPDATE jobs SET request=? WHERE id=?`, makeRequest(first.ID, first.Task, first.Source), first.ID); err != nil {
				t.Fatal(err)
			}
			secondTask, assignment, receipt, second := newID(), newID(), newID(), newID()
			if err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','second','review',?)`, secondTask, first.Agent); e != nil {
					return e
				}
				secondParent := parent
				if mode == "different-parent" {
					secondParent = newID()
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','other parent','assigned',?)`, secondParent, first.Agent); e != nil {
						return e
					}
				}
				if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, secondParent, secondTask); e != nil {
					return e
				}
				if e := addMessage(tx, assignment, first.Agent, other, "po", "work", "alpha", secondTask); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, other, first.Agent, "worker", "receipt", "alpha", secondTask); e != nil {
					return e
				}
				_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','pending',?,0)`, second, first.Agent, secondTask, receipt, makeRequest(second, secondTask, receipt))
				return e
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "private" {
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, first.Agent, "operator", "private note", "alpha", first.Task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "recovered-receipt" {
				if _, err := s.db.Exec(`INSERT INTO workspace_receipt_recoveries(job_id,request_id,prior_diagnostic,receipt_id,review_job_id) SELECT id,?,'original',?,? FROM jobs WHERE task_id=? AND kind='work'`, newID(), first.Source, first.ID, first.Task); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "receipt-file" {
				if _, err := s.db.Exec(`INSERT INTO attachments VALUES(?,?,'evidence','text/plain',?)`, newID(), first.Source, []byte("file")); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "parent-hold" {
				if _, err := s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, parent); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "complete" {
				raw, e := scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, first.ID))
				if e != nil {
					t.Fatal(e)
				}
				if e = raw.decodeRequest(); e != nil {
					t.Fatal(e)
				}
				raw.Request.TechnicalHoldSelection = true
				payload, e := json.Marshal(raw.Request)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = s.db.Exec(`UPDATE jobs SET request=? WHERE id=?`, payload, first.ID); e != nil {
					t.Fatal(e)
				}
			}
			batch, err := s.claim(nil)
			if mode == "persistent" && err == nil && batch != nil {
				if bound, e := s.preparePersistentWorkspace(*batch); e != nil || !bound {
					t.Fatalf("leader workspace: bound=%v err=%v", bound, e)
				}
				started := false
				if e := s.startGate(context.Background(), *batch, func() error { started = true; return nil }); e != nil || !started {
					t.Fatalf("leader start=%v err=%v", started, e)
				}
			}
			if mode == "singleton" || mode == "private" || mode == "recovered-receipt" || mode == "different-model" || mode == "different-parent" || mode == "receipt-file" || mode == "parent-hold" {
				if err != nil || batch == nil || batch.ID != first.ID || batch.Kind != "review" {
					t.Fatalf("file-bearing review was batched: %+v %v", batch, err)
				}
				return
			}
			if err != nil || batch == nil || batch.Kind != "po_review_batch" || len(batch.Request.ReviewBatch) != 2 {
				t.Fatalf("batch=%+v error=%v", batch, err)
			}
			if batch.Request.TechnicalHoldSelection || batch.Request.AllowTechnicalHoldResolution {
				t.Fatal("batch retained technical-hold capability")
			}
			if mode == "active-leader" {
				task, source, id := newID(), newID(), newID()
				if e := s.write(func(tx *sql.Tx) error {
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','done','completed',?)`, task, first.Agent); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, task); e != nil {
						return e
					}
					if e := addMessage(tx, source, first.Agent, first.Agent, "po", "done", "alpha", task); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','completed',?,0)`, id, first.Agent, task, source, []byte("{}")); e != nil {
						return e
					}
					return s.maybeFollowParent(tx, job{ID: id, Task: task, Project: "alpha"})
				}); e != nil {
					t.Fatal(e)
				}
				var delivered sql.NullString
				if e := s.db.QueryRow(`SELECT delivered_source_id FROM po_parent_outcome_events WHERE job_id=?`, id).Scan(&delivered); e != nil || delivered.Valid {
					t.Fatalf("active batch incorrectly woke parent: %v %v", delivered, e)
				}
				return
			}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Task: first.Task, Recipient: worker}, {Type: "report", Project: "alpha", Task: first.Task, Body: "First reviewed"}, {Type: "accept_result", Project: "alpha", Task: secondTask, Recipient: other}, {Type: "report", Project: "alpha", Task: secondTask, Body: "Second reviewed"}}}
			if mode == "private-after-claim" {
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, first.Agent, "operator", "private note", "alpha", first.Task)
				}); err != nil {
					t.Fatal(err)
				}
				result.Actions[3].Body = "private note"
			}
			if mode == "partial" {
				result.Actions = result.Actions[:2]
			}
			if mode == "invalid-child" {
				result.Actions[2].Recipient = worker
			}
			if mode == "hold" {
				result.Actions = append(result.Actions[:2], runtimeapi.Action{Type: "hold_task", Project: "alpha", Task: secondTask, Body: "Revision needs a corrected receipt."})
			}
			if mode == "approval" {
				result.Actions = append(result.Actions[:2], runtimeapi.Action{Type: "request_approval", Project: "alpha", Task: secondTask, Title: "Choose", Body: "Choose the direction."})
			}
			if mode == "foreign" {
				result.Actions = append(result.Actions, runtimeapi.Action{Type: "report", Project: "alpha", Task: newID(), Body: "Foreign"})
			}
			if mode == "stopped" {
				if _, err = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "no-launch" {
				err = s.complete(*batch, runtimeapi.Result{}, nil, nil, batchNoLaunch{})
			} else if mode == "unknown" {
				dir := s.dir
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				s, err = Open(Options{Directory: dir})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if _, err = s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=?`, batch.ID); err != nil {
					t.Fatal(err)
				}
				recovered, e := s.claim(nil)
				if e != nil || recovered == nil || recovered.ID != batch.ID || recovered.Status != "submitted" || len(recovered.Request.ReviewBatch) != 2 {
					t.Fatalf("restart leader=%+v error=%v", recovered, e)
				}
				err = s.disposition(batch.ID, "uncertain", "unknown outcome", 0)
			} else {
				err = s.finish(*batch, result)
			}
			if err != nil {
				t.Fatal(err)
			}
			var history int
			if e := s.db.QueryRow(`SELECT count(*) FROM po_review_batch_history WHERE leader_id=?`, batch.ID).Scan(&history); e != nil || history != 2 {
				t.Fatalf("batch history=%d %v", history, e)
			}
			if mode == "private-after-claim" {
				var n int
				if e := s.db.QueryRow(`SELECT count(*) FROM messages WHERE task_id=? AND sender=? AND text LIKE '%private note%'`, secondTask, first.Agent).Scan(&n); e != nil || n != 0 {
					t.Fatalf("cross-child private output=%d %v", n, e)
				}
			}
			if mode == "partial" || mode == "unknown" {
				var delivered, pending int
				if e := s.db.QueryRow(`SELECT count(*),COALESCE(sum(delivered_source_id IS NULL),0) FROM po_parent_outcome_events WHERE parent_task_id=?`, parent).Scan(&delivered, &pending); e != nil || delivered == 0 || pending != 0 {
					t.Fatalf("parent outcomes=%d pending=%d error=%v", delivered, pending, e)
				}
				var summary string
				if e := s.db.QueryRow(`SELECT m.text FROM po_parent_outcome_events e JOIN messages m ON m.id=e.delivered_source_id WHERE e.parent_task_id=? LIMIT 1`, parent).Scan(&summary); e != nil || !strings.Contains(summary, "Batched review") {
					t.Fatalf("wake missing batch diagnostic: %q %v", summary, e)
				}
			}
			for i, id := range []string{first.ID, second} {
				var status string
				want := "pending"
				if mode == "complete" || mode == "persistent" || mode == "hold" || mode == "approval" || ((mode == "partial" || mode == "invalid-child") && i == 0) {
					want = "completed"
				}
				if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status != want {
					t.Fatalf("job %s status=%s error=%v", id, status, err)
				}
			}
			if mode == "hold" {
				var n int
				if e := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, secondTask).Scan(&n); e != nil || n != 1 {
					t.Fatalf("hold count=%d error=%v", n, e)
				}
			}
			if mode == "approval" {
				var n int
				if e := s.db.QueryRow(`SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, secondTask).Scan(&n); e != nil || n != 1 {
					t.Fatalf("approval count=%d error=%v", n, e)
				}
			}
			if mode == "no-launch" {
				var n int
				if err = s.db.QueryRow(`SELECT count(*) FROM po_review_batch_members WHERE leader_id=?`, batch.ID).Scan(&n); err != nil || n != 0 {
					t.Fatalf("unstarted links=%d %v", n, err)
				}
				claimed, e := s.claim(nil)
				if e != nil || claimed == nil || claimed.Kind != "review" {
					t.Fatalf("unstarted batch did not release singleton: %+v %v", claimed, e)
				}
				return
			}
			if mode != "complete" && mode != "persistent" {
				claimed, e := s.claim(nil)
				if e != nil {
					t.Fatal(e)
				}
				if claimed != nil && (claimed.ID == first.ID || claimed.ID == second) {
					t.Fatal("unresolved review was replayed")
				}
			}
		})
	}
}
