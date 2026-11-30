package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func addAcceptedIndependentFixtureIssue(t *testing.T, c *outcomeCycle, issue, after string, event bool) string {
	t.Helper()
	child, input, receipt, report, review := newID(), newID(), newID(), newID(), newID()
	if err := c.f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha',?,'completed',?)`, child, "Accepted "+issue, c.f.po); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, c.f.task, child); err != nil {
			return err
		}
		if err := addMessage(tx, input, c.f.po, c.worker, "po", "Completed implementation assignment", "alpha", child); err != nil {
			return err
		}
		if err := addMessage(tx, receipt, c.worker, c.f.po, "worker", "Independent child evidence", "alpha", child); err != nil {
			return err
		}
		if err := addMessage(tx, report, c.f.po, c.f.po, "po", "Accepted existing evidence", "alpha", child); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'work','completed','{}',0),(?,?,'alpha',?,?,'review','pending','{}',0)`, newID(), c.worker, child, input, review, c.f.po, child, receipt); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, review); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE job_timing SET settled_at=(SELECT settled_at+1 FROM job_timing WHERE job_id=?) WHERE job_id=?`, after, review); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, child, report, review); err != nil {
			return err
		}
		var plan string
		var payload []byte
		if err := tx.QueryRow(`SELECT j.id,j.result FROM po_assignment_plans p JOIN jobs j ON j.id=p.job_id WHERE p.parent_task_id=?`, c.f.task).Scan(&plan, &payload); err != nil {
			return err
		}
		if issue == "new" {
			if _, err := tx.Exec(`UPDATE po_assignment_plan_rows SET child_task_id=? WHERE plan_job_id=? AND item_key='new'`, child, plan); err != nil {
				return err
			}
		} else {
			result, err := decodePersistedResult(payload)
			if err != nil {
				return err
			}
			action := runtimeapi.Action{Type: "queue_work_item", Recipient: c.worker, Title: "Independent fixture work", Body: "Collect evidence", PlanKey: issue,
				ExternalIssueSource: "tracker:fixture", ExternalIssueID: issue, ExternalIssueRole: "implementation"}
			position := len(result.Actions)
			result.Actions = append(result.Actions, action)
			payload, err = json.Marshal(result)
			if err != nil {
				return err
			}
			fingerprint, err := planActionFingerprint(action)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE jobs SET result=? WHERE id=?`, payload, plan); err != nil {
				return err
			}
			if _, err = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,child_task_id)
				VALUES(?,?,?,?,?,'applied',?)`, plan, position, issue, position, fingerprint, child); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO project_tracked_issues VALUES('alpha','tracker:fixture',?) ON CONFLICT DO NOTHING`, issue); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_tracked_issue_work VALUES('alpha','tracker:fixture',?,'implementation',?)`, issue, child); err != nil {
			return err
		}
		if event {
			_, err := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) VALUES(?,?,?)`, review, c.f.task, child)
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return review
}

func TestIndependentPreapplyFailureAllowsOnlyNewDisjointOutcomes(t *testing.T) {
	for _, outcome := range []string{"starts-work", "all-proposals-rejected", "fresh-uncertainty-fences", "stale-goal"} {
		t.Run(outcome, func(t *testing.T) {
			c := newOutcomeCycle(t)
			defer c.f.s.Close()
			failed, err := c.f.s.claim(nil)
			if err != nil || failed == nil || failed.ID != c.firstWake {
				t.Fatalf("claim original independent wake: %v", err)
			}
			markUncertain := func(wake *job) {
				c.f.s.timingReturn(wake.ID, c.f.s.timingInvoke(wake.ID))
				if err := c.f.s.disposition(wake.ID, "uncertain", independentPreapplyRoleDiagnostic, 0); err != nil {
					t.Fatal(err)
				}
			}
			markUncertain(failed)
			newer := addAcceptedIndependentFixtureIssue(t, c, "new", failed.ID, true)
			if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var available, waiting int
			if err = c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND delivered_source_id IS NULL),
				(SELECT count(*) FROM workflow_notices WHERE event_key=?)`, newer, "independent-preapply-wait:"+newer).Scan(&available, &waiting); err != nil || available != 1 || waiting != 1 {
				t.Fatalf("overlapping-only event was lost: available=%d notices=%d error=%v", available, waiting, err)
			}
			addAcceptedIndependentFixtureIssue(t, c, "fresh", failed.ID, false)
			if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			fresh, err := c.f.s.claim(nil)
			if err != nil || fresh == nil || !fresh.Request.IndependentParentOutcome || fresh.ID == failed.ID {
				t.Fatalf("claim new disjoint wake: %v", err)
			}
			var pins int
			if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_issues WHERE source_id=? AND issue_id='fresh' AND worker_id=?`, fresh.Source, c.worker).Scan(&pins); err != nil || pins != 1 {
				t.Fatalf("current disjoint issue/worker pin missing: pins=%d error=%v", pins, err)
			}
			var oldPins int
			if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_issues WHERE source_id=? AND issue_id='new'`, fresh.Source).Scan(&oldPins); err != nil || oldPins != 0 {
				t.Fatalf("old uncertain issue was offered again: pins=%d error=%v", oldPins, err)
			}
			if err := c.f.s.complete(*failed, runtimeapi.Result{Text: "Unauthenticated output"}, nil, nil, nil); !errors.Is(err, errConflict) {
				t.Fatalf("old uncertain job accepted replay: %v", err)
			}
			if outcome == "fresh-uncertainty-fences" {
				markUncertain(fresh)
				addAcceptedIndependentFixtureIssue(t, c, "later", fresh.ID, true)
				if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
				var wakes int
				if err = c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_preapply_wakes`).Scan(&wakes); err != nil || wakes != 1 {
					t.Fatalf("fresh uncertainty produced another wake: count=%d error=%v", wakes, err)
				}
				c.fenceIntact(t)
				return
			}
			proposal := func(issue string) runtimeapi.Action {
				return runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Scoped evidence", Body: "Collect a separate prerequisite", Recipient: c.worker,
					ExternalIssueSource: "tracker:fixture", ExternalIssueID: issue, ExternalIssueRole: "evidence"}
			}
			if outcome == "stale-goal" {
				if _, err := c.f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
				started := false
				if err := c.f.s.startGate(context.Background(), *fresh, func() error { started = true; return nil }); !errors.Is(err, runtimeapi.ErrStartWithheld) || started {
					t.Fatalf("stale scope reached start: started=%v error=%v", started, err)
				}
				if err := c.f.s.complete(*fresh, runtimeapi.Result{Actions: []runtimeapi.Action{proposal("fresh")}}, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				var jobs int
				if err := c.f.s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_children WHERE source_id=?`, fresh.Source).Scan(&jobs); err != nil || jobs != 0 {
					t.Fatalf("stale scope created work: jobs=%d error=%v", jobs, err)
				}
				return
			}
			actions := []runtimeapi.Action{proposal("new")}
			if outcome == "starts-work" {
				actions = append(actions, proposal("fresh"))
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{Actions: actions}, nil
			})
			if err = c.f.s.runJob(context.Background(), runner, *fresh); err != nil {
				t.Fatal(err)
			}
			if err = c.f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var rejected, left, bound, wakes int
			var oldState string
			err = c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_independent_outcome_proposals WHERE job_id=? AND status='rejected'),
				(SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND delivered_source_id IS NULL),
				(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=?),
				(SELECT count(*) FROM po_independent_outcome_preapply_wakes),status FROM jobs WHERE id=?`,
				fresh.ID, newer, failed.Source, failed.ID).Scan(&rejected, &left, &bound, &wakes, &oldState)
			if err != nil || rejected != 1 || bound != 1 || wakes != 1 || oldState != "uncertain" {
				t.Fatalf("old or new scope changed incorrectly: rejected=%d left=%d bound=%d wakes=%d old=%s error=%v", rejected, left, bound, wakes, oldState, err)
			}
			if outcome == "all-proposals-rejected" {
				if left != 1 {
					t.Fatal("entirely rejected proposals consumed the newer event")
				}
			} else {
				leaf, err := c.f.s.claim(nil)
				if err != nil || leaf == nil || leaf.Kind != "work" || leaf.Agent != c.worker || left != 0 {
					t.Fatalf("claim disjoint worker with eligible settled event: left=%d error=%v", left, err)
				}
				started := false
				worker := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
					if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Text: "Independent evidence collected"}, nil
				})
				if err := c.f.s.runJob(context.Background(), worker, *leaf); err != nil || !started {
					t.Fatalf("independent worker started=%v error=%v", started, err)
				}
			}
			c.fenceIntact(t)
		})
	}
}
