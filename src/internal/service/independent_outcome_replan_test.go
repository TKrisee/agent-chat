package service

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestExpandedOutcomeReplanStartsOnlyNewPairOnce(t *testing.T) {
	c := newOutcomeCycle(t)
	t.Cleanup(func() { _ = c.f.s.Close() })
	// Model the old version's narrower immutable candidate snapshot.
	if _, err := c.f.s.db.Exec(`DELETE FROM po_independent_outcome_issues WHERE source_id=? AND tracker='tracker:fixture' AND issue_id='new'`, c.firstWakeSource); err != nil {
		t.Fatal(err)
	}
	old, err := c.f.s.claim(nil)
	if err != nil || old == nil || old.ID != c.firstWake {
		t.Fatalf("old wake claim: %v", err)
	}
	if err = c.f.s.complete(*old, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "Prior progress."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var reserved int
	if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=?`, c.firstWakeSource).Scan(&reserved); err != nil || reserved == 0 {
		t.Fatalf("old events=%d: %v", reserved, err)
	}
	if err = c.f.s.Close(); err != nil {
		t.Fatal(err)
	}
	c.reopen(t)
	if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var retry, source string
	if err = c.f.s.db.QueryRow(`SELECT j.id,r.retry_source_id FROM po_independent_outcome_replans r JOIN jobs j ON j.source_id=r.retry_source_id WHERE r.original_source_id=?`, c.firstWakeSource).Scan(&retry, &source); err != nil {
		t.Fatal(err)
	}
	var pins int
	if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_issues WHERE source_id=? AND tracker='tracker:fixture' AND issue_id='new' AND worker_id=?`, source, c.worker).Scan(&pins); err != nil || pins != 1 {
		t.Fatalf("new pins=%d: %v", pins, err)
	}
	if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var links, still int
	if err = c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_independent_outcome_replans WHERE original_source_id=?),(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=?)`, c.firstWakeSource, c.firstWakeSource).Scan(&links, &still); err != nil || links != 1 || still != reserved {
		t.Fatalf("links=%d old events=%d: %v", links, still, err)
	}
	started := make(chan runtimeapi.Request, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
		if r.ID == retry {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Title: "Independent evidence", Body: "Produce the authorized prerequisite.", Recipient: c.worker, ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "evidence"}}}, nil
		}
		if r.Kind == "work" {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			started <- r
			return runtimeapi.Result{Text: "done"}, nil
		}
		return runtimeapi.Result{Text: "done"}, nil
	})
	stop := runTest(t, c.f.s, runner)
	defer stop()
	select {
	case r := <-started:
		if r.AgentID != c.worker {
			t.Fatalf("wrong worker %s", r.AgentID)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("no worker start")
	}
	c.fenceIntact(t)
}

func TestExpandedOutcomeReplanSkipsNoExpansionAndStaleGoal(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_expansion", true: "stale_goal"}[stale], func(t *testing.T) {
			c := newOutcomeCycle(t)
			defer c.f.s.Close()
			if stale {
				if _, err := c.f.s.db.Exec(`DELETE FROM po_independent_outcome_issues WHERE source_id=?`, c.firstWakeSource); err != nil {
					t.Fatal(err)
				}
			}
			old, err := c.f.s.claim(nil)
			if err != nil || old == nil {
				t.Fatalf("claim: %v", err)
			}
			if err = c.f.s.complete(*old, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "Prior progress."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if stale {
				if _, err = c.f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
			}
			if err = c.f.s.write(func(tx *sql.Tx) error { return c.f.s.reconcileExpandedIndependentOutcomes(tx) }); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_replans WHERE original_source_id=?`, c.firstWakeSource).Scan(&n); err != nil || n != 0 {
				t.Fatalf("unexpected retries=%d: %v", n, err)
			}
		})
	}
}

func TestExpandedOutcomeReplanDoesNotReturnToOlderWake(t *testing.T) {
	c := newOutcomeCycle(t)
	defer c.f.s.Close()
	completeProgress := func(wake *job, simulateOldPins bool) {
		t.Helper()
		if simulateOldPins {
			if _, err := c.f.s.db.Exec(`DELETE FROM po_independent_outcome_issues WHERE source_id=?`, wake.Source); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.f.s.complete(*wake, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "Fixture progress."}}}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	older, err := c.f.s.claim(nil)
	if err != nil || older == nil || older.ID != c.firstWake {
		t.Fatalf("older wake claim: %v", err)
	}
	completeProgress(older, true)
	if err := c.f.s.write(func(tx *sql.Tx) error {
		source, event := newID(), newID()
		if err := addMessage(tx, source, "service", c.f.po, "system", "Later reviewed outcome", "alpha", c.heldChild); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at)
			VALUES(?,?,'alpha',?,?,'review','completed','{}','invalid runtime result: fixture rejection',0)`, event, c.f.po, c.heldChild, source); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) VALUES(?,?,?)`, event, c.f.task, c.heldChild); err != nil {
			return err
		}
		return c.f.s.reconcileProjectWakes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	latest, err := c.f.s.claim(nil)
	if err != nil || latest == nil || !latest.Request.IndependentParentOutcome || latest.Source == older.Source {
		t.Fatalf("latest wake claim: %v", err)
	}
	completeProgress(latest, true)
	if err := c.f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	retry, err := c.f.s.claim(nil)
	if err != nil || retry == nil || !retry.Request.IndependentParentOutcome {
		t.Fatalf("retry wake claim: %v", err)
	}
	var original string
	if err := c.f.s.db.QueryRow(`SELECT original_source_id FROM po_independent_outcome_replans WHERE retry_source_id=?`, retry.Source).Scan(&original); err != nil || original != latest.Source {
		t.Fatalf("wrong original wake reused: source=%s error=%v", original, err)
	}
	completeProgress(retry, false)
	if err := c.f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var replans, reserved int
	err = c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_independent_outcome_replans),
		(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id IN (?,?))`, older.Source, latest.Source).Scan(&replans, &reserved)
	if err != nil || replans != 1 || reserved != 2 {
		t.Fatalf("older wake resurfaced or reservations changed: replans=%d reserved=%d error=%v", replans, reserved, err)
	}
}
