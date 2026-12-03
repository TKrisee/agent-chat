package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndependentParentWakeStartsWorkerWithoutChangingSourceHold(t *testing.T) {
	t.Run("active-project-goal", func(t *testing.T) {
		independentParentWakeStartsWorker(t, true, false)
	})
	t.Run("authorized-assignment-without-project-goal", func(t *testing.T) {
		independentParentWakeStartsWorker(t, false, false)
	})
	t.Run("exhausted-assignment-without-project-goal", func(t *testing.T) {
		independentParentWakeStartsWorker(t, false, true)
	})
}

func independentParentWakeStartsWorker(t *testing.T, goal, exhausted bool) {
	t.Helper()
	f := newFastHandoffE2E(t)
	if exhausted {
		// This case never starts the runner, so runTest does not close the store.
		t.Cleanup(func() {
			if err := f.s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	source := addFastHandoffAssignment(t, f, "Held source", "assigned")
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var sourceJob, sourceMessage string
	if err = f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&sourceJob, &sourceMessage); err != nil {
		t.Fatal(err)
	}
	err = f.s.write(func(tx *sql.Tx) error {
		if !goal {
			if _, err := tx.Exec(`DELETE FROM project_goal_revisions WHERE project_id='alpha'`); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM project_goals WHERE project_id='alpha'`); err != nil {
				return err
			}
		}
		if exhausted {
			var assignmentJob string
			if err := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, f.task).Scan(&assignmentJob); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,'alpha')`, assignmentJob, f.task); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason)
                VALUES(?,0,'blocked item',0,'fixture','blocked','Await the original approved revision.')`, assignmentJob); err != nil {
				return err
			}
		}
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, rootPath); e != nil {
			return e
		}
		_, e := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, sourceJob)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.complete(job{ID: sourceJob, Agent: f.po, Project: "alpha", Task: source, Source: sourceMessage, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held fixture", Recipient: ""}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var target, outcome string
	if exhausted {
		var requests int
		if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind IN ('po_followup','root_independent_backlog')`).Scan(&requests); err != nil {
			t.Fatal(err)
		}
		if err := f.s.db.QueryRow(`SELECT outcome FROM independent_parent_wakes WHERE source_job_id=?`, sourceJob).Scan(&outcome); err != nil || outcome != "unavailable" || requests != 0 {
			t.Fatalf("exhausted destination outcome=%s retry jobs=%d: %v", outcome, requests, err)
		}
		return
	}
	if err = f.s.db.QueryRow(`SELECT COALESCE(target_task_id,''),outcome FROM independent_parent_wakes WHERE source_job_id=?`, sourceJob).Scan(&target, &outcome); err != nil || target != f.task || outcome != "po" {
		t.Fatalf("target=%s outcome=%s: %v", target, outcome, err)
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "po_followup":
			if req.TaskID != f.task {
				return runtimeapi.Result{}, fmt.Errorf("wrong parent")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent fixture", Body: "Inspect only this fixture."}}}, nil
		case "work":
			if req.Workspace != filepath.Join(rootPath, req.ID) {
				return runtimeapi.Result{}, fmt.Errorf("unexpected workspace")
			}
			if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
				return runtimeapi.Result{}, e
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "done"}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Fixture reviewed."}}}, nil
		default:
			return runtimeapi.Result{Text: "No additional work."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	until := time.Now().Add(15 * time.Second)
	for {
		var started int
		err := f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=?`, f.task).Scan(&started)
		if err != nil {
			t.Fatal(err)
		}
		if started == 1 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no independent worker start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var held, planningQueued, planningInvoked, workerQueued, launched int64
	if err := f.s.db.QueryRow(`SELECT held_message.at, planning_time.enqueued_at, attempt.invoked_at, worker_time.enqueued_at, m.at
        FROM independent_parent_wakes wake
        JOIN task_holds source_hold ON source_hold.job_id=wake.source_job_id
        JOIN messages held_message ON held_message.id=source_hold.root_source_id
        JOIN jobs planning ON planning.source_id=wake.wake_source_id AND planning.kind='po_followup'
        JOIN job_timing planning_time ON planning_time.job_id=planning.id
        JOIN job_attempt_timing attempt ON attempt.job_id=planning.id
        JOIN po_work_items item ON item.parent_task_id=wake.target_task_id
        JOIN jobs worker ON worker.task_id=item.child_task_id AND worker.kind='work'
        JOIN job_timing worker_time ON worker_time.job_id=worker.id
        JOIN workflow_notices notice ON notice.event_key='start:'||worker.id
        JOIN messages m ON m.id=notice.message_id
        WHERE wake.source_job_id=?`, sourceJob).Scan(&held, &planningQueued, &planningInvoked, &workerQueued, &launched); err != nil {
		t.Fatal(err)
	}
	t.Logf("Hold receipt to worker launch %d ms (planning enqueue +%d ms, planning invoke +%d ms, worker enqueue +%d ms)",
		launched-held, planningQueued-held, planningInvoked-held, workerQueued-held)
	var hold, markers int
	if err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'),(SELECT count(*) FROM independent_parent_wakes WHERE source_job_id=?)`, source, sourceJob).Scan(&hold, &markers); err != nil || hold != 1 || markers != 1 {
		var sourceStatus string
		_ = f.s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, source).Scan(&sourceStatus)
		var diagnostic string
		_ = f.s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, sourceJob).Scan(&diagnostic)
		t.Logf("source status=%s diagnostic=%s", sourceStatus, diagnostic)
		t.Fatalf("source hold=%d markers=%d: %v", hold, markers, err)
	}
}

func TestIndependentBacklogFallbackThroughWorkerStart(t *testing.T) {
	for _, mode := range []string{"no_grant", "delegate", "no_action", "resolve_pending", "resolve_uncertain", "during_root", "dormant_snapshot", "dormant_overlap", "dormant_worker_overlap", "dormant_worker_unbound", "active_snapshot"} {
		t.Run(mode, func(t *testing.T) {
			grant := mode != "no_grant"
			dormant := strings.HasPrefix(mode, "dormant_")
			f := newFastHandoffE2E(t)
			source := addFastHandoffAssignment(t, f, "Held source", "assigned")
			retiredTask := newID()
			snapshotParent := newID()
			rootPath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var sourceJob, sourceMessage string
			if err = f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&sourceJob, &sourceMessage); err != nil {
				t.Fatal(err)
			}
			err = f.s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, rootPath); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.task); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, sourceJob); e != nil {
					return e
				}
				if grant {
					if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
						return e
					}
					if e := recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake); e != nil {
						return e
					}
					if mode == "delegate" {
						if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Distinct fixture','completed',?)`, retiredTask, f.po); e != nil {
							return e
						}
						if _, e := tx.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)`, f.priorOrigin, f.po, f.po); e != nil {
							return e
						}
						if _, e := tx.Exec(`INSERT INTO project_team_retired(kind,id,reset_id) VALUES('task',?,?)`, retiredTask, f.priorOrigin); e != nil {
							return e
						}
					}
				}
				if mode == "active_snapshot" || dormant {
					status := "blocked"
					if mode == "active_snapshot" {
						status = "assigned"
					}
					if _, err := tx.Exec("INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'alpha','Saved plan parent',?,?)", snapshotParent, status, f.po); err != nil {
						return err
					}
					assignment := newID()
					if err := addMessage(tx, assignment, root, f.po, "root", "Saved plan assignment.", "alpha", snapshotParent); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO backlog_snapshots(id,project_id,parent_id,po_id,grant_origin,goal_revision,assignment_id,source_project)
						VALUES(?,'alpha',?,?,?,?,?,'fixture')`, f.priorOrigin, snapshotParent, f.po, f.priorOrigin, f.revision, assignment); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO backlog_snapshot_issues(snapshot_id,issue_id,revision,title,source_status,state_type,description,ordinal,disposition,worker_id,work_title,brief)
						VALUES(?,'FIX-99','fixture-revision','Original reserved issue','Open','started','Original source',0,'ready',?,'Original reserved issue','Exact saved brief.')`, f.priorOrigin, f.worker); err != nil {
						return err
					}
				}

				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = f.s.complete(job{ID: sourceJob, Agent: f.po, Project: "alpha", Task: source, Source: sourceMessage, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held fixture"}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var count int
			if err = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='root_independent_backlog' AND status='pending'`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if !grant || mode == "active_snapshot" {
				if count != 0 {
					t.Fatal("fallback queued despite absent grant or assigned snapshot")
				}
				f.s.Close()
				return
			}
			if count != 1 {
				t.Fatalf("fallback jobs=%d", count)
			}
			if mode == "resolve_pending" || mode == "resolve_uncertain" {
				var fallback, task string
				if err = f.s.db.QueryRow(`SELECT id,COALESCE(task_id,'') FROM jobs WHERE kind='root_independent_backlog'`).Scan(&fallback, &task); err != nil || task != "" {
					t.Fatalf("fallback not taskless: %q %v", task, err)
				}
				decision := newID()
				text := "Continue " + source
				err = f.s.write(func(tx *sql.Tx) error {
					if _, e := tx.Exec(`UPDATE jobs SET status='completed' WHERE task_id=? AND kind='task_blocked' AND status IN ('pending','submitted','running')`, source); e != nil {
						return e
					}
					if mode == "resolve_uncertain" {
						if _, e := tx.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, fallback); e != nil {
							return e
						}
					}
					return addMessage(tx, decision, operator, root, "operator", text, "", "")
				})
				if err != nil {
					t.Fatal(err)
				}
				err = f.s.write(func(tx *sql.Tx) error {
					return f.s.resolveHold(tx, job{Agent: root, Kind: "operator_message", Source: decision}, runtimeapi.Action{Type: "resolve_hold", Project: "alpha", Task: source, Body: text})
				})
				if err != nil {
					t.Fatalf("taskless %s fallback blocked hold resolution: %v", mode, err)
				}
				var status string
				if err = f.s.db.QueryRow(`SELECT status FROM task_holds WHERE task_id=?`, source).Scan(&status); err != nil || status != "resolved" {
					t.Fatalf("hold=%q %v", status, err)
				}
				f.s.Close()
				return
			}
			delegate := runtimeapi.Action{Type: "delegate", Project: "alpha", Title: "Distinct fixture", Body: "Inspect another authorized fixture."}
			var dispatched atomic.Bool
			if mode == "dormant_overlap" {
				delegate.Body = "Reimplement the saved tracked issue FIX-99 under another title."
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "root_independent_backlog":
					if mode == "no_action" {
						return runtimeapi.Result{Text: "No distinct work is ready."}, nil
					}
					if mode == "during_root" {
						if _, e := f.s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.task); e != nil {
							return runtimeapi.Result{}, e
						}
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{delegate}}, nil
				case "po_followup":
					if mode == "during_root" && req.TaskID == f.task && dispatched.CompareAndSwap(false, true) {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent work", Body: "Inspect fixture."}}}, nil
					}
					return runtimeapi.Result{Text: "No further work."}, nil
				case "scope_decision":
					return runtimeapi.Result{Actions: []runtimeapi.Action{delegate}}, nil
				case "scope_review":
					return runtimeapi.Result{Text: "Ready for bounded review."}, nil
				case "assignment":
					work := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent work", Body: "Inspect fixture."}
					if mode == "dormant_snapshot" || mode == "dormant_worker_overlap" {
						work.PlanKey = "independent-inspection"
						work.ExternalIssueSource, work.ExternalIssueID, work.ExternalIssueRole = "tracker", "FIX-88", "inspection"
						if mode == "dormant_worker_overlap" {
							work.ExternalIssueID = "fix-99"
						}
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{work}}, nil

				case "work":
					if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
						return runtimeapi.Result{}, e
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "done"}, nil
				default:
					return runtimeapi.Result{Text: "No further work."}, nil
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			until := time.Now().Add(15 * time.Second)
			if mode == "dormant_overlap" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'
					AND status='completed' AND diagnostic LIKE '%reserved by a saved backlog plan%'`)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Distinct fixture'")
				return
			}

			if mode == "dormant_worker_overlap" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='blocked' AND reason LIKE '%reserved by a saved backlog plan%'`)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent work'")
				return
			}

			if mode == "dormant_worker_unbound" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE kind='assignment' AND status='completed'
					AND diagnostic LIKE '%requires the exact tracker identity%'`)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent work'")
				return
			}

			if mode == "no_action" {
				for {
					if err = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='root_independent_backlog' AND status='completed'`).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count == 1 {
						break
					}
					if time.Now().After(until) {
						t.Fatal("no-op did not complete")
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err = f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
					t.Fatal(err)
				}
				if err = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'`).Scan(&count); err != nil || count != 1 {
					t.Fatalf("no-op self-woke: %d %v", count, err)
				}
				return
			}
			for {
				if err = f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks c ON c.id=j.task_id WHERE c.title='Independent work'`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count == 1 {
					break
				}
				if time.Now().After(until) {
					t.Fatal("fallback did not start worker")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if mode == "dormant_snapshot" {
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM project_tracked_issue_work w JOIN tasks t ON t.id=w.child_task_id
					WHERE w.source='tracker' AND w.issue_id='FIX-88' AND t.title='Independent work'`)
				for i := 0; i < 2; i++ {
					if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
						t.Fatal(err)
					}
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'")
				waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_snapshots b JOIN tasks t ON t.id=b.parent_id
					JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id WHERE t.id=? AND t.status='blocked'
					AND b.status='planning' AND i.child_id IS NULL`, snapshotParent)
			}

			var held int
			if mode == "during_root" {
				var target, outcome string
				if err = f.s.db.QueryRow(`SELECT COALESCE(target_task_id,''),outcome FROM independent_parent_wakes WHERE source_job_id=?`, sourceJob).Scan(&target, &outcome); err != nil || target != f.task || outcome != "po" {
					t.Fatalf("commit reroute target=%q outcome=%q: %v", target, outcome, err)
				}
				if err = f.s.db.QueryRow(`SELECT count(*) FROM tasks WHERE title='Distinct fixture' AND project_id='alpha'`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("fallback created extra task %d: %v", count, err)
				}
			} else {
				var next string
				if err = f.s.db.QueryRow(`SELECT next_task_id FROM independent_parent_wakes WHERE source_job_id=?`, sourceJob).Scan(&next); err != nil || next == "" || next == retiredTask {
					t.Fatalf("wrong next task %q: %v", next, err)
				}
			}
			if err = f.s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, source).Scan(&held); err != nil || held != 1 {
				t.Fatalf("source hold=%d %v", held, err)
			}
		})
	}
}

func TestIndependentBacklogReroutesWhenParentBecomesReady(t *testing.T) {
	for _, mode := range []string{"before_claim", "before_start"} {
		t.Run(mode, func(t *testing.T) { independentBacklogRerouteFixture(t, mode) })
	}
}

func independentBacklogRerouteFixture(t *testing.T, mode string) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	source := addFastHandoffAssignment(t, f, "Held source", "assigned")
	var sourceJob, sourceMessage string
	if err := f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&sourceJob, &sourceMessage); err != nil {
		t.Fatal(err)
	}
	err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.task); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, sourceJob); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.complete(job{ID: sourceJob, Agent: f.po, Project: "alpha", Task: source, Source: sourceMessage, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held fixture"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var rootJob string
	if err = f.s.db.QueryRow(`SELECT id FROM jobs WHERE kind='root_independent_backlog' AND status='pending'`).Scan(&rootJob); err != nil {
		t.Fatal(err)
	}
	var first *job
	if mode == "before_start" {
		first, err = f.s.claim(nil)
		if err != nil || first == nil || first.Kind != "root_independent_backlog" {
			t.Fatalf("claim fallback %+v %v", first, err)
		}
		called := false
		runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if _, e := f.s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.task); e != nil {
				return runtimeapi.Result{}, e
			}
			e := runtimeapi.StartThroughGate(ctx, func() error { called = true; return nil })
			return runtimeapi.Result{}, e
		})
		if err = f.s.runJob(context.Background(), runner, *first); err != nil {
			t.Fatal(err)
		}
		if called {
			t.Fatal("Root native start callback ran")
		}
	} else if _, err = f.s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.task); err != nil {
		t.Fatal(err)
	}
	first, err = f.s.claim(nil)
	if err != nil {
		t.Fatal(err)
	}
	if first != nil && first.Kind == "root_independent_backlog" {
		t.Fatal("Root fallback launched despite ready parent")
	}
	if first == nil {
		first, err = f.s.claim(nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if first == nil || first.Kind != "po_followup" || first.Task != f.task {
		t.Fatalf("target PO not selected: %+v", first)
	}
	var status, diagnostic string
	if err = f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, rootJob).Scan(&status, &diagnostic); err != nil || status != "completed" || diagnostic == "" {
		t.Fatalf("fallback status=%s diagnostic=%q: %v", status, diagnostic, err)
	}
	var starts int
	wantInvocations := 0
	if mode == "before_start" {
		wantInvocations = 1
	}
	if err = f.s.db.QueryRow(`SELECT count(*) FROM job_attempt_timing WHERE job_id=? AND invoked_at IS NOT NULL`, rootJob).Scan(&starts); err != nil || starts != wantInvocations {
		t.Fatalf("Root invocation=%d %v", starts, err)
	}
}

func TestIndependentWakeRejectsChangedAuthorityBeforeClaim(t *testing.T) {
	for _, mode := range []string{"goal", "po", "retired_target"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			source := addFastHandoffAssignment(t, f, "Held source", "assigned")
			var sourceJob, sourceMessage string
			if err := f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&sourceJob, &sourceMessage); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.db.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, sourceJob); err != nil {
				t.Fatal(err)
			}
			if err := f.s.complete(job{ID: sourceJob, Agent: f.po, Project: "alpha", Task: source, Source: sourceMessage, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held fixture"}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var wake string
			if err := f.s.db.QueryRow(`SELECT wake_source_id FROM independent_parent_wakes WHERE source_job_id=? AND outcome='po'`, sourceJob).Scan(&wake); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "goal":
				if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
			case "po":
				other := newID()
				if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,'New PO','po','alpha','model','medium')`, other); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec(`UPDATE projects SET po_id=? WHERE id='alpha'`, other); err != nil {
					t.Fatal(err)
				}
			case "retired_target":
				if _, err := f.s.db.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)`, f.priorOrigin, f.po, f.po); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec(`INSERT INTO project_team_retired(kind,id,reset_id) VALUES('task',?,?)`, f.task, f.priorOrigin); err != nil {
					t.Fatal(err)
				}
			}
			got, err := f.s.claim(map[string]bool{root: true})
			if err != nil {
				t.Fatal(err)
			}
			if got != nil && got.Source == wake {
				t.Fatalf("stale wake claimed: %+v", got)
			}
			var n int
			if err = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE source_id=? AND status IN ('submitted','running')`, wake).Scan(&n); err != nil || n != 0 {
				t.Fatalf("stale wake active=%d: %v", n, err)
			}
			if err = f.s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, f.task).Scan(&n); err != nil || n != 0 {
				t.Fatalf("stale wake work=%d: %v", n, err)
			}
		})
	}
}

func TestIndependentFallbackSuccessorDoesNotReuseGrant(t *testing.T) {
	for _, distinct := range []bool{false, true} {
		t.Run(fmt.Sprint(distinct), func(t *testing.T) {
			f := newFastHandoffE2E(t)
			if !distinct {
				defer f.s.Close()
			}
			source := addFastHandoffAssignment(t, f, "Held predecessor", "assigned")
			var prior, msg string
			if err := f.s.db.QueryRow(`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, source).Scan(&prior, &msg); err != nil {
				t.Fatal(err)
			}
			if err := f.s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.task); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
					return e
				}
				if e := recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake); e != nil {
					return e
				}
				_, e := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, prior)
				return e
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.s.complete(job{ID: prior, Agent: f.po, Project: "alpha", Task: source, Source: msg, Kind: "assignment", Status: "submitted", Request: runtimeapi.Request{Role: "po"}}, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Body: "Held"}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var successor, successorJob string
			successor = addFastHandoffAssignment(t, f, "Fallback successor", "assigned")
			if err := f.s.db.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, successor).Scan(&successorJob); err != nil {
				t.Fatal(err)
			}
			if err := f.s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`UPDATE independent_parent_wakes SET next_task_id=? WHERE source_job_id=?`, successor, prior); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, successor); e != nil {
					return e
				}
				if _, e := tx.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, successorJob); e != nil {
					return e
				}
				if distinct {
					if _, e := tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.task); e != nil {
						return e
					}
				}
				if e := f.s.recordIndependentParentSource(tx, successorJob); e != nil {
					return e
				}
				return f.s.dispatchIndependentParent(tx, successorJob)
			}); err != nil {
				t.Fatal(err)
			}
			var outcome, disposition, target string
			if err := f.s.db.QueryRow(`SELECT outcome,COALESCE(root_disposition,''),COALESCE(target_task_id,'') FROM independent_parent_wakes WHERE source_job_id=?`, successorJob).Scan(&outcome, &disposition, &target); err != nil {
				t.Fatal(err)
			}
			if distinct {
				if outcome != "po" || target != f.task {
					t.Fatalf("target=%q outcome=%q", target, outcome)
				}
				runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
					if req.Kind == "po_followup" {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent successor work", Body: "Inspect this independently."}}}, nil
					}
					if req.Kind == "work" {
						if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
							return runtimeapi.Result{}, err
						}
						runtimeapi.NotifyStart(ctx)
					}
					return runtimeapi.Result{Text: "done"}, nil
				})
				stop := runTest(t, f.s, runner)
				defer stop()
				deadline := time.Now().Add(15 * time.Second)
				for {
					var started int
					if err := f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=?`, f.task).Scan(&started); err != nil {
						t.Fatal(err)
					}
					if started == 1 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("independent worker did not start")
					}
					time.Sleep(20 * time.Millisecond)
				}
			} else if outcome != "unavailable" || disposition == "" {
				t.Fatalf("outcome=%q disposition=%q", outcome, disposition)
			}
			var n int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("fallback count=%d err=%v", n, err)
			}
			if !distinct {
				// Model a fallback persisted by the older version before the new fence.
				wake := newID()
				if err := f.s.write(func(tx *sql.Tx) error {
					if _, e := tx.Exec(`UPDATE jobs SET status='completed' WHERE kind='root_independent_backlog'`); e != nil {
						return e
					}
					if e := addMessage(tx, wake, "service", root, "system", "Old queued assessment", "alpha", ""); e != nil {
						return e
					}
					if _, e := tx.Exec(`UPDATE independent_parent_wakes SET outcome='root',wake_source_id=?,grant_origin=?,root_attempted=1 WHERE source_job_id=?`, wake, f.priorOrigin, successorJob); e != nil {
						return e
					}
					manager, e := getAgent(tx, root)
					if e != nil {
						return e
					}
					return f.s.enqueue(tx, manager, "alpha", "", wake, "root_independent_backlog", "old assessment")
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.claim(map[string]bool{}); err != nil {
					t.Fatal(err)
				}
				var status, diag string
				if err := f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE source_id=? AND kind='root_independent_backlog'`, wake).Scan(&status, &diag); err != nil || status != "completed" || diag == "" {
					t.Fatalf("old fallback status=%q diagnostic=%q err=%v", status, diag, err)
				}
			}
		})
	}
}
