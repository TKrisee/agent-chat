package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func retireTaskForTest(s *Service, project, task string) error {
	return s.write(func(tx *sql.Tx) error {
		var po, reset string
		var seq int64
		if err := tx.QueryRow(`SELECT po_id FROM projects WHERE id=?`, project).Scan(&po); err != nil {
			return err
		}
		// A reset is keyed by its operator request message.
		if err := tx.QueryRow(`SELECT id,seq FROM messages WHERE sender='operator' AND recipient='root' ORDER BY seq DESC LIMIT 1`).Scan(&reset, &seq); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,?,?,?,?)`, reset, project, po, po, seq); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO project_team_retired(kind,id,reset_id) VALUES('task',?,?)`, task, reset)
		return err
	})
}

// A reconsidered parent gets one report wake. If its authority changes after
// the wake is queued but before it starts, the start gate withholds it; the
// next claim settles it instead of leaving a pending job that blocks the
// parent and a team reset forever.
func TestReconsideredParentWakeSettlesWhenAuthorityChangesBeforeStart(t *testing.T) {
	for _, mode := range []string{"current", "goal changed", "parent retired"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			var rootTurns, assignments, mutated atomic.Int32
			work := func(key, issue string) runtimeapi.Action {
				return runtimeapi.Action{Type: "queue_work_item", Recipient: "Reviewer", Title: key, Body: "Produce the scoped evidence.", PlanKey: key,
					ExternalIssueSource: "tracker:fixture", ExternalIssueID: issue, ExternalIssueRole: "verification"}
			}
			oldFirst, oldSecond := work("Earlier input", "case-a"), work("Earlier dependent", "case-b")
			oldFirst.PlanBlockedReason = "The allowed test source has not arrived."
			oldSecond.DependsOn = []string{oldFirst.PlanKey}
			prior := func() (string, string, error) {
				var parent, plan string
				err := s.db.QueryRow(`SELECT parent_task_id,job_id FROM po_assignment_plans ORDER BY rowid LIMIT 1`).Scan(&parent, &plan)
				return parent, plan, err
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					if rootTurns.Add(1) == 1 {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "fixture", Title: "Earlier assignment", Body: "Plan the two authorized verification steps."}}}, nil
					}
					parent, _, err := prior()
					if err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "fixture", Title: "Current assignment", Body: "Use the cleared alternative in the recorded scope.", ReplanFromTask: parent}}}, nil
				case "assignment":
					if assignments.Add(1) == 1 {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Reviewer"}, oldFirst, oldSecond}}, nil
					}
					_, plan, err := prior()
					if err != nil {
						return runtimeapi.Result{}, err
					}
					first, second := work("Replacement input", "case-a"), work("Replacement dependent", "case-b")
					first.PlanPredecessor = plan + "/" + oldFirst.PlanKey
					second.PlanPredecessor = plan + "/" + oldSecond.PlanKey
					second.DependsOn = []string{first.PlanKey}
					return runtimeapi.Result{Actions: []runtimeapi.Action{first, second}}, nil
				case "work":
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "The scoped evidence is ready."}, nil
				case "review":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted the exact evidence."}}}, nil
				case "po_followup":
					parent, _, err := prior()
					if err != nil {
						return runtimeapi.Result{}, err
					}
					if req.TaskID == parent && req.DeltaPlanning {
						return runtimeapi.Result{}, fmt.Errorf("reconsidered parent wake retained delta planning")
					}
					if req.TaskID == parent && mode != "current" && mutated.Add(1) == 1 {
						var e error
						if mode == "goal changed" {
							e = s.write(func(tx *sql.Tx) error {
								return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal", Project: "fixture", Body: "Keep the verification project current."})
							})
						} else {
							e = retireTaskForTest(s, "fixture", parent)
						}
						if e != nil {
							return runtimeapi.Result{}, e
						}
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					if req.TaskID == parent {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Original scope complete."}}}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Both revised steps are complete."}}}, nil
				}
				return runtimeapi.Result{Text: "Recorded."}, nil
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Set up the authorized verification project.")
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='assignment' AND status='completed' AND COALESCE(diagnostic,'')=''`)
			parent, plan, err := prior()
			if err != nil {
				t.Fatal(err)
			}
			sendProjectPlanRequest(t, s, "Reconsider assignment "+parent+" using the cleared alternative.")
			waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_plan_supersessions x JOIN tasks child ON child.id=x.child_task_id AND child.status='completed' WHERE x.prior_plan_id=?`, plan)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_replan_parent_wakes WHERE prior_task_id=?`, parent)
			wakeJobs := `SELECT count(*) FROM jobs j JOIN po_replan_parent_wakes w ON w.source_id=j.source_id AND w.prior_task_id=j.task_id WHERE j.task_id=?`
			if mode == "current" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN po_replan_parent_wakes w ON w.source_id=j.source_id JOIN accepted_task_reports r ON r.job_id=j.id AND r.task_id=w.prior_task_id
					WHERE w.prior_task_id=? AND j.kind='po_followup' AND j.status='completed' AND COALESCE(j.diagnostic,'')=''`, parent)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='completed'`, parent)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM workflow_notices WHERE event_key LIKE 'replan-wake-stale:%'`)
				waitProjectPlanCount(t, s, 1, wakeJobs, parent)
				return
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN po_replan_parent_wakes w ON w.source_id=j.source_id JOIN workflow_notices n ON n.event_key='replan-wake-stale:'||j.id
				WHERE w.prior_task_id=? AND j.kind='po_followup' AND j.status='completed' AND j.result IS NULL AND j.diagnostic=?`, parent, staleReplanParentWakeDiagnostic)
			if mutated.Load() != 1 {
				t.Fatalf("authority changed %d times", mutated.Load())
			}
			// Reconciliation may run again; the settled wake is never retried.
			for range 3 {
				if err := s.write(func(tx *sql.Tx) error { return s.reconcileSupersededParentReports(tx, "fixture") }); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(200 * time.Millisecond)
			waitProjectPlanCount(t, s, 1, wakeJobs, parent)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running','uncertain')`, parent)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM accepted_task_reports WHERE task_id=?`, parent)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM tasks WHERE id=? AND status='completed'`, parent)
			// The archived rows and their accepted supersessions stay recorded.
			waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=? AND child_task_id IS NULL AND item_key IN (?,?)`, plan, oldFirst.PlanKey, oldSecond.PlanKey)
			waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_plan_supersessions WHERE prior_plan_id=?`, plan)
			var po string
			if err := s.db.QueryRow(`SELECT po_id FROM projects WHERE id='fixture'`).Scan(&po); err != nil {
				t.Fatal(err)
			}
			// The stale-wake assertions concern the old parent, but team reset
			// intentionally fences every active job in the project. Let the
			// independently running successor settle before stopping the project.
			deadline := time.Now().Add(5 * time.Second)
			for {
				var active int
				if err := s.db.QueryRow(`SELECT count(*) FROM jobs j WHERE (j.project_id='fixture' OR j.task_id IN (SELECT id FROM tasks WHERE project_id='fixture') OR j.agent_id IN (SELECT id FROM agents WHERE project_id='fixture')) AND j.status IN ('pending','submitted','running') AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)`).Scan(&active); err != nil {
					t.Fatal(err)
				}
				if active == 0 {
					break
				}
				if time.Now().After(deadline) {
					rows, err := querySlice(s.db, `SELECT kind||':'||status FROM jobs WHERE project_id='fixture' AND status IN ('pending','submitted','running') ORDER BY rowid`, func(r *sql.Rows) (string, error) { var value string; e := r.Scan(&value); return value, e })
					if err != nil {
						t.Fatal(err)
					}
					t.Fatalf("project jobs did not settle: %v", rows)
				}
				time.Sleep(20 * time.Millisecond)
			}
			call := func(path, body string) (int, string) {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, r)
				return w.Code, strings.TrimSpace(w.Body.String())
			}
			if code, body := call("/api/projects/fixture/stop", ""); code != http.StatusOK {
				t.Fatalf("stop %d %s", code, body)
			}
			waitProjectPlanCount(t, s, 1, wakeJobs, parent)
			if code, body := call("/api/projects/fixture/team-reset", `{"id":"`+newID()+`","expected_po_id":"`+po+`"}`); code != http.StatusOK {
				t.Fatalf("team reset %d %s", code, body)
			}
		})
	}
}
