package service

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProjectPlanReconsidersExactArchivedRows(t *testing.T) {
	for _, mode := range []string{"same parent", "root replan", "unbound parent", "missing operator selector", "missing predecessor dependency"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			var rootTurns, assignments atomic.Int32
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
					a := runtimeapi.Action{Type: "delegate", Project: "fixture", Title: "Current assignment", Body: "Use the cleared alternative in the recorded scope."}
					if mode != "unbound parent" {
						a.ReplanFromTask = parent
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{a}}, nil
				case "assignment", "po_continue":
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
					if mode == "unbound parent" {
						if len(req.ReplanPlanRows) != 0 {
							return runtimeapi.Result{}, fmt.Errorf("unlinked assignment received another parent's rows")
						}
						return runtimeapi.Result{Actions: []runtimeapi.Action{first, work("Independent work", "case-independent")}}, nil
					}
					if len(req.ReplanPlanRows) != 2 || req.ReplanPlanRows[0].Reference != first.PlanPredecessor || req.ReplanPlanRows[1].Reference != second.PlanPredecessor || !slices.Equal(req.ReplanPlanRows[1].UnresolvedPredecessors, []string{first.PlanPredecessor}) {
						return runtimeapi.Result{}, fmt.Errorf("exact reconsideration input was not offered")
					}
					if mode == "missing predecessor dependency" {
						second.DependsOn = nil
					}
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
					if mode != "unbound parent" {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Both revised steps are complete."}}}, nil
					}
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
			if mode == "same parent" {
				if code := postContinuation(s, parent, "Use the cleared alternative and redeclare both steps."); code != http.StatusAccepted {
					t.Fatalf("continue returned %d", code)
				}
			} else if mode == "unbound parent" || mode == "missing operator selector" {
				sendProjectPlanRequest(t, s, "Reconsider the exact earlier verification scope using the cleared alternative.")
			} else {
				sendProjectPlanRequest(t, s, "Reconsider assignment "+parent+" using the cleared alternative.")
			}
			if mode == "missing operator selector" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='operator_message' AND diagnostic LIKE '%operator input does not identify this earlier assignment%'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='assignment'`)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM po_replan_assignments`)
				return
			}
			if mode == "unbound parent" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Replacement input' AND status='blocked' AND reason LIKE '%not offered%'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks child ON child.id=j.task_id WHERE j.kind='work' AND child.title='Independent work'`)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM po_plan_supersessions`)
				return
			}
			if mode == "missing predecessor dependency" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Replacement dependent' AND status='blocked' AND reason LIKE '%unresolved predecessor dependency%'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_plan_supersessions x JOIN workflow_notices n ON n.event_key='start:'||(SELECT id FROM jobs WHERE task_id=x.child_task_id AND kind='work') WHERE x.prior_plan_id=?`, plan)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM project_tracked_issue_work WHERE issue_id='case-b'`)
				return
			}
			waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_plan_supersessions x JOIN tasks child ON child.id=x.child_task_id AND child.status='completed' JOIN jobs j ON j.task_id=child.id AND j.kind='work' JOIN workflow_notices n ON n.event_key='start:'||j.id WHERE x.prior_plan_id=?`, plan)
			waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=? AND child_task_id IS NULL AND (item_key=? AND status='blocked' AND reason=? OR item_key=? AND status='pending' AND reason=?)`, plan, oldFirst.PlanKey, oldFirst.PlanBlockedReason, oldSecond.PlanKey, "Required work is blocked: "+oldFirst.PlanKey)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE status='completed' AND id=(SELECT next.parent_task_id FROM po_plan_supersessions x JOIN po_assignment_plans next ON next.job_id=x.plan_id WHERE x.prior_plan_id=? LIMIT 1)`, plan)
		})
	}
}
