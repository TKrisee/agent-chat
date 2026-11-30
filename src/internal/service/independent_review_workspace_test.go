package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestIndependentReviewsRehomeAndStartWithoutOldWriter(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
	rootJob := newID()
	var originalJob string
	oldChild := newID()
	childA, childB, childC := newID(), newID(), newID()
	workerA, workerB, workerC := newID(), newID(), newID()
	var oldReview, reviewA, reviewB, failedReview, correction, sameChild string
	err := f.s.write(func(tx *sql.Tx) error {
		if e := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, f.task, f.po).Scan(&originalJob); e != nil {
			return e
		}
		req := runtimeapi.Request{ID: originalJob, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", InitialProjectPlan: true, ReferenceSelection: true}
		body, e := json.Marshal(req)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, body, originalJob); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, 'active',?)`, f.task, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); e != nil {
			return e
		}
		for _, a := range []struct{ id, name string }{{workerA, "Review-a"}, {workerB, "Review-b"}, {workerC, "Review-c"}} {
			if _, e = tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, a.id, a.name); e != nil {
				return e
			}
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		for _, item := range []struct {
			child, worker string
			out           *string
		}{{oldChild, f.worker, &oldReview}, {childA, workerA, &reviewA}, {childB, workerB, &reviewB}, {childC, workerC, &failedReview}} {
			input, receipt, work := newID(), newID(), newID()
			if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Fixture child','review',?)`, item.child, f.po); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, item.child); e != nil {
				return e
			}
			if e = addMessage(tx, input, f.po, item.worker, "po", "Scoped assignment", "alpha", item.child); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed',?,0)`, work, item.worker, item.child, input, []byte("{}")); e != nil {
				return e
			}
			if e = addMessage(tx, receipt, item.worker, f.po, "worker", "Scoped receipt", "alpha", item.child); e != nil {
				return e
			}
			if item.child == childA {
				if _, e = tx.Exec(`INSERT INTO attachments VALUES(?,?,?,?,?)`, newID(), receipt, "fixture.txt", "text/plain", []byte("fixture")); e != nil {
					return e
				}
			}
			if e = safeEnqueueReview(f.s, tx, po, item.child, receipt); e != nil {
				return e
			}
			if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='review'`, receipt).Scan(item.out); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture unknown' WHERE id=?`, oldReview); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='fixture rejected' WHERE id=?`, failedReview); e != nil {
			return e
		}
		var correctionReceipt string
		if e = tx.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, failedReview).Scan(&correctionReceipt); e != nil {
			return e
		}
		correctionSource := newID()
		if e = addMessage(tx, correctionSource, "service", f.po, "system", "Correct the exact receipt review.", "alpha", childC); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,review_id) VALUES(?,?,1,'review',?,?)`, correctionSource, failedReview, f.priorAssignment, correctionReceipt); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_child_receipt_corrections(source_id,task_id,review_job_id,parent_task_id) VALUES(?,?,?,?)`, correctionSource, childC, failedReview, f.task); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", childC, correctionSource, "po_followup", "Review the exact receipt."); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='po_followup'`, correctionSource).Scan(&correction); e != nil {
			return e
		}
		// A newer receipt for the same uncertain child must not be rehomed.
		newer := newID()
		if e = addMessage(tx, newer, f.worker, f.po, "worker", "Newer receipt", "alpha", oldChild); e != nil {
			return e
		}
		if e = safeEnqueueReview(f.s, tx, po, oldChild, newer); e != nil {
			return e
		}
		return tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='review'`, newer).Scan(&sameChild)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error { return f.s.rehomeIndependentReviews(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error { return f.s.rehomeIndependentReviews(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
	var count, oldPersist, sameMoved int
	if err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM independent_review_workspaces),(SELECT count(*) FROM persistent_workspace_jobs WHERE job_id=?),(SELECT count(*) FROM independent_review_workspaces WHERE job_id=?)`, oldReview, sameChild).Scan(&count, &oldPersist, &sameMoved); err != nil {
		t.Fatal(err)
	}
	if count != 3 || oldPersist != 1 || sameMoved != 0 {
		t.Fatalf("markers=%d old=%d same=%d", count, oldPersist, sameMoved)
	}
	// A separately resolved predecessor does not invalidate an already-pinned
	// independent scope. Roll back this hypothetical change before real starts.
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, oldReview); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, reviewA))
	if err == nil {
		err = raw.decodeRequest()
	}
	var valid bool
	if err == nil {
		valid, err = f.s.validIndependentReview(tx, raw.job)
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || !valid {
		t.Fatalf("resolved predecessor invalidated independent scope: %v %v", valid, err)
	}
	// An old-workspace alias and a changed goal must never pass the gate.
	err = f.s.write(func(tx *sql.Tx) error {
		raw, e := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, reviewA))
		if e != nil {
			return e
		}
		if e = raw.decodeRequest(); e != nil {
			return e
		}
		found := false
		for i := range raw.Request.Context {
			if len(raw.Request.Context[i].Attachments) != 0 {
				raw.Request.Context[i].Attachments[0].SourcePath = "/outside/old-workspace"
				found = true
			}
		}
		if !found {
			t.Fatal("fixture receipt attachment missing")
		}
		ok, e := f.s.validIndependentReview(tx, raw.job)
		if e != nil {
			return e
		}
		if ok {
			t.Fatal("old-workspace alias accepted")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err = f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	raw, err = scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, reviewA))
	if err == nil {
		err = raw.decodeRequest()
	}
	if err == nil {
		valid, err = f.s.validIndependentReview(tx, raw.job)
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || valid {
		t.Fatalf("changed goal accepted: %v %v", valid, err)
	}
	// Restart from durable reservations before any rehomed review starts.
	dir := f.s.dir
	if err = f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s, err = Open(Options{Directory: dir, Poll: 15 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	starts := make(chan string, 3)
	fake := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.Kind != "review" && req.Kind != "po_followup" {
			return runtimeapi.Result{}, fmt.Errorf("unexpected kind %s", req.Kind)
		}
		if req.Kind == "po_followup" && !req.ChildReceiptOnly {
			t.Error("correction lost receipt-only constraint")
		}
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		starts <- req.ID
		var sender string
		for _, m := range req.Context {
			if m.Role == "worker" {
				sender = m.Sender
			}
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: sender}, {Type: "report", Body: "Reviewed fixture."}}}, nil
	})
	stop := runTest(t, f.s, fake)
	defer stop()
	seen := map[string]bool{}
	for len(seen) < 3 {
		select {
		case id := <-starts:
			seen[id] = true
		case <-time.After(12 * time.Second):
			t.Fatalf("only %d reviews started", len(seen))
		}
	}
	if !seen[reviewA] || !seen[reviewB] || !seen[correction] || seen[oldReview] || seen[sameChild] {
		t.Fatal("wrong reviews started")
	}
}

func safeEnqueueReview(s *Service, tx *sql.Tx, po agent, task, receipt string) error {
	return s.enqueue(tx, po, "alpha", task, receipt, "review", "Review the scoped receipt.")
}

func TestIndependentReviewMissingMarkerParksBeforeClaim(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
	source := newID()
	var jobID string
	err := f.s.write(func(tx *sql.Tx) error {
		if e := addMessage(tx, source, f.worker, f.po, "worker", "Fixture receipt", "alpha", f.task); e != nil {
			return e
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", f.task, source, "review", "Review fixture."); e != nil {
			return e
		}
		raw, e := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE source_id=? AND kind='review'`, source))
		if e != nil {
			return e
		}
		if e = raw.decodeRequest(); e != nil {
			return e
		}
		jobID = raw.ID
		raw.Request.IndependentReviewIsolation = true
		payload, e := json.Marshal(raw.Request)
		if e != nil {
			return e
		}
		_, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, payload, jobID)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		job, e := f.s.claim(map[string]bool{})
		if e != nil {
			t.Fatal(e)
		}
		if job != nil {
			t.Fatal("markerless isolated review claimed")
		}
	}
	var status, diagnostic string
	var attempts int
	if err = f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,''),(SELECT count(*) FROM job_attempt_timing WHERE job_id=jobs.id) FROM jobs WHERE id=?`, jobID).Scan(&status, &diagnostic, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || diagnostic != "Independent review requires inspection before launch." || attempts != 0 {
		t.Fatalf("not parked: %s %q attempts=%d", status, diagnostic, attempts)
	}
}
