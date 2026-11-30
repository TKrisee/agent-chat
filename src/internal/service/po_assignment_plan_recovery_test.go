package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"encoding/json"
	"testing"
)

func TestLegacyPlanCommunicationsRecoveryIsAtomicAndIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stale     bool
		malformed bool
	}{{"admit", false, false}, {"changed goal", true, false}, {"invalid result", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			t.Cleanup(func() { _ = f.s.Close() })
			rootJob := newID()
			var planJob string
			req := runtimeapi.Request{AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", InitialProjectPlan: true, ReferenceSelection: true}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Project: "alpha", Title: "Recovery-worker"},
				{Type: "queue_work_item", Project: "alpha", Title: "Do the work", Body: "Perform the authorized fixture task.", Recipient: "Recovery-worker", PlanKey: "work"},
				{Type: "post_group", Body: "Plan is ready."},
			}}
			if tc.malformed {
				result.Actions[1].PlanKey = ""
			}
			resultBytes, e := json.Marshal(result)
			if e != nil {
				t.Fatal(e)
			}
			e = f.s.write(func(tx *sql.Tx) error {
				if e := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, f.task, f.po).Scan(&planJob); e != nil {
					return e
				}
				req.ID = planJob
				reqBytes, e := json.Marshal(req)
				if e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, 'active',?)`, f.task, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); e != nil {
					return e
				}
				if _, e = tx.Exec(`UPDATE jobs SET status='completed',request=?,result=?,diagnostic=? WHERE id=?`, reqBytes, resultBytes, legacyPlanCommunicationsDiagnostic, planJob); e != nil {
					return e
				}
				if _, e = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.task); e != nil {
					return e
				}
				if tc.stale {
					_, e = tx.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID())
					return e
				}
				return nil
			})
			if e != nil {
				t.Fatal(e)
			}
			var feedBefore int64
			if e = f.s.db.QueryRow(`SELECT COALESCE(max(version),0) FROM state_feed`).Scan(&feedBefore); e != nil {
				t.Fatal(e)
			}
			if !tc.stale {
				tx, err := f.s.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if err = f.s.recoverLegacyPlanCommunications(tx, "alpha"); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				if err = tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				var n int
				if err = f.s.db.QueryRow(`SELECT count(*) FROM po_assignment_plan_recoveries WHERE job_id=?`, planJob).Scan(&n); err != nil || n != 0 {
					t.Fatalf("rollback left recovery marker: %d %v", n, err)
				}
			}
			for i := 0; i < 2; i++ {
				if e = f.s.write(func(tx *sql.Tx) error { return f.s.recoverLegacyPlanCommunications(tx, "alpha") }); e != nil {
					t.Fatal(e)
				}
			}
			var plans, children, markers int
			var state, diagnostic string
			var stored []byte
			if e = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_assignment_plans WHERE job_id=?),(SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM po_assignment_plan_recoveries WHERE job_id=?),t.status,j.diagnostic,j.result FROM tasks t JOIN jobs j ON j.id=? WHERE t.id=?`, planJob, f.task, planJob, planJob, f.task).Scan(&plans, &children, &markers, &state, &diagnostic, &stored); e != nil {
				t.Fatal(e)
			}
			if string(stored) != string(resultBytes) || diagnostic != legacyPlanCommunicationsDiagnostic {
				t.Fatal("original result or diagnostic changed")
			}
			view, e := f.s.state()
			if e != nil {
				t.Fatal(e)
			}
			found := false
			for _, job := range view.Jobs {
				if job.ID == planJob {
					found = true
					if job.Superseded != (!tc.stale && !tc.malformed) || job.Diagnostic != legacyPlanCommunicationsDiagnostic {
						t.Fatalf("incorrect recovery projection: %+v", job)
					}
				}
			}
			if !found {
				t.Fatal("assignment missing from state")
			}
			if tc.stale {
				if plans != 0 || children != 0 || markers != 0 || state != "blocked" {
					t.Fatalf("stale recovered: %d %d %d %s", plans, children, markers, state)
				}
			} else if tc.malformed {
				if plans != 0 || children != 0 || markers != 1 || state != "blocked" {
					t.Fatalf("invalid result applied: %d %d %d %s", plans, children, markers, state)
				}
			} else if plans != 1 || children != 1 || markers != 1 || state != "assigned" {
				var status, reason string
				_ = f.s.db.QueryRow(`SELECT status,reason FROM po_assignment_plan_rows WHERE plan_job_id=?`, planJob).Scan(&status, &reason)
				t.Logf("plan row: %s %s", status, reason)
				t.Fatalf("not recovered exactly once: %d %d %d %s", plans, children, markers, state)
			}
			if !tc.stale && !tc.malformed {
				var jobFeed int64
				if e = f.s.db.QueryRow(`SELECT version FROM state_feed WHERE kind='job' AND entity=?`, planJob).Scan(&jobFeed); e != nil || jobFeed <= feedBefore {
					t.Fatalf("recovery projection not in delta feed: %d %v", jobFeed, e)
				}
				var communicationStatus string
				if e = f.s.db.QueryRow(`SELECT status FROM po_assignment_plan_communications WHERE plan_job_id=? AND action_type='post_group'`, planJob).Scan(&communicationStatus); e != nil || communicationStatus != "rejected" {
					t.Fatalf("blank-project communication: %q %v", communicationStatus, e)
				}
			}
		})
	}
}
