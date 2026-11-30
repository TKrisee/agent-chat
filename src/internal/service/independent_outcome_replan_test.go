package service

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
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

func TestExpandedOutcomeReplanFailureReportsOriginalReservations(t *testing.T) {
	for _, failure := range []string{"storage-preparation", "storage-start-gate", "stale-authority"} {
		t.Run(failure, func(t *testing.T) {
			c := newOutcomeCycle(t)
			defer c.f.s.Close()
			if _, err := c.f.s.db.Exec(`DELETE FROM po_independent_outcome_issues WHERE source_id=?`, c.firstWakeSource); err != nil {
				t.Fatal(err)
			}
			original, err := c.f.s.claim(nil)
			if err != nil || original == nil || original.ID != c.firstWake {
				t.Fatalf("original wake claim: %v", err)
			}
			if err = c.f.s.complete(*original, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "Prior progress."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			reservations := func() [][4]string {
				rows, err := querySlice(c.f.s.db, `SELECT job_id,parent_task_id,child_task_id,delivered_source_id FROM po_parent_outcome_events WHERE delivered_source_id=? ORDER BY job_id`, func(row *sql.Rows) ([4]string, error) {
					var event [4]string
					err := row.Scan(&event[0], &event[1], &event[2], &event[3])
					return event, err
				}, original.Source)
				if err != nil {
					t.Fatal(err)
				}
				return rows
			}
			before := reservations()
			if len(before) == 0 {
				t.Fatal("original wake lacks reserved child events")
			}
			if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var retryID, retrySource string
			if err = c.f.s.db.QueryRow(`SELECT j.id,r.retry_source_id FROM po_independent_outcome_replans r JOIN jobs j ON j.source_id=r.retry_source_id WHERE r.original_source_id=?`, original.Source).Scan(&retryID, &retrySource); err != nil {
				t.Fatal(err)
			}
			noticeKey := "independent-outcome-storage:" + retryID
			if failure == "stale-authority" {
				noticeKey = "independent-outcome-stale:" + retryID
				if _, err = c.f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
				if retry, err := c.f.s.claim(nil); err != nil || retry != nil {
					t.Fatalf("stale re-offer claim: %+v error=%v", retry, err)
				}
			} else {
				retry, err := c.f.s.claim(nil)
				if err != nil || retry == nil || retry.ID != retryID {
					t.Fatalf("re-offer claim: %v", err)
				}
				if _, _, err = c.f.s.prepareCleanWorkspace(*retry); err != nil {
					t.Fatal(err)
				}
				breakCustody := func() error {
					if err := os.Remove(retry.Request.Workspace); err != nil {
						return err
					}
					return os.WriteFile(retry.Request.Workspace, []byte("Unexpected replacement"), 0600)
				}
				if failure == "storage-preparation" {
					if err := breakCustody(); err != nil {
						t.Fatal(err)
					}
				}
				invoked, launched := false, false
				runner := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
					invoked = true
					if err := breakCustody(); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{}, runtimeapi.StartThroughGate(ctx, func() error { launched = true; return nil })
				})
				if err := c.f.s.runJob(context.Background(), runner, *retry); err != nil || launched || invoked != (failure == "storage-start-gate") {
					t.Fatalf("storage failure runner invoked=%v callback launched=%v error=%v", invoked, launched, err)
				}
			}
			if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var note, status string
			var links, retryEvents, storageFences int
			err = c.f.s.db.QueryRow(`SELECT m.text,j.status,(SELECT count(*) FROM po_independent_outcome_replans),
				(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=j.source_id),
				(SELECT count(*) FROM po_independent_outcome_storage_failures WHERE wake_source_id=j.source_id)
				FROM workflow_notices n JOIN messages m ON m.id=n.message_id JOIN jobs j ON j.id=? AND j.source_id=? WHERE n.event_key=?`, retryID, retrySource, noticeKey).
				Scan(&note, &status, &links, &retryEvents, &storageFences)
			if err != nil || status != "completed" || links != 1 || retryEvents != 0 || storageFences != 0 || !slices.Equal(before, reservations()) {
				t.Fatalf("linked failure altered reserved state: status=%s links=%d retry events=%d storage fences=%d error=%v", status, links, retryEvents, storageFences, err)
			}
			if !strings.Contains(note, retryID) || !strings.Contains(note, original.ID) || !strings.Contains(note, fmt.Sprintf("delivered child events (%d)", len(before))) ||
				!strings.Contains(note, "This one-time re-offer is settled") || !strings.Contains(note, "A new eligible child outcome can drive normal planning") || strings.Contains(note, "returned to normal reconciliation") {
				t.Fatalf("notice omits exact original reservations: %q", note)
			}
			c.fenceIntact(t)
		})
	}
}
