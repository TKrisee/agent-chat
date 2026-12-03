package service

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const correctionPreapplyShapeReason = "Native output did not match the required structured response; inspect the result before any new run."

func jobDiagnostic(t *testing.T, f stallFixture, id string) string {
	t.Helper()
	var status, diagnostic string
	if err := f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, id).Scan(&status, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if status != "completed" {
		t.Fatalf("job %s is %s", id, status)
	}
	return diagnostic
}

func TestPlanRetirementGroupingCorrection(t *testing.T) {
	testPOGroupingCorrection(t, false, "dispatch", "repeat", "newer_parent_job", "ordinary_report_rejection")
}

func TestParentHoldGroupingCorrection(t *testing.T) {
	testPOGroupingCorrection(t, true, "dispatch", "repeat", "hold_progress", "ordinal_two", "no_direct_assignment", "report_rejection", "different_failure", "uncertain_preapply", "private_blocker")
}

func testPOGroupingCorrection(t *testing.T, hold bool, scenarios ...string) {
	t.Helper()
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			if code := postBacklogIntake(f.s, newID(), "Complete the authorized fixture scope."); code != 201 {
				t.Fatal(code)
			}
			rootTurn := claimBacklogStep(t, f.s, "operator_message")
			completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "delegate", Project: "alpha", Title: "Mixed result fixture", Body: "Finish evidence and separately run the independent archive check."},
			}})
			assignment := claimBacklogStep(t, f.s, "assignment")
			completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Recipient: f.worker, Title: "Existing evidence", Body: "Provide fixture evidence.", PlanKey: "evidence"},
				{Type: "queue_work_item", Title: "Obsolete prerequisite", Body: "Old input.", PlanKey: "obsolete", PlanBlockedReason: "Awaiting input."},
			}})
			work := claimBacklogStep(t, f.s, "work")
			completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Evidence supplied."})
			review := claimBacklogStep(t, f.s, "review")
			completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted."},
			}})
			first := claimBacklogStep(t, f.s, "po_followup")
			if len(first.Request.PlanRetirementRows) != 1 {
				t.Fatalf("expected exact retirement offer, got %d", len(first.Request.PlanRetirementRows))
			}
			dispatch := runtimeapi.Action{Type: "queue_work_item", Recipient: f.worker, Title: "Independent archive check", Body: "Verify the authorized local fixture.", PlanKey: "archive-check"}
			mixed := runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "retire_plan_row", PlanPredecessor: first.Request.PlanRetirementRows[0].Reference, Body: "This dependency is obsolete."}, dispatch,
			}}
			holdAction := runtimeapi.Action{Type: "hold_task", Project: "alpha", Body: "The separate external prerequisite is unavailable."}
			progressAction := runtimeapi.Action{Type: "report_progress", Project: "alpha", Recipient: root, Body: "Fixture transport report for Root."}
			rejectedRule := invalidPlanRetirementGrouping.Error()
			correctionText := "No retirement, staffing or dispatch from the rejected proposal was applied"
			if hold {
				mixed.Actions = []runtimeapi.Action{dispatch, progressAction, holdAction}
				rejectedRule = invalidParentHoldGrouping.Error()
				correctionText = "No hold, progress note or dispatch from that result was applied"
			}
			if scenario == "ordinary_report_rejection" {
				requireRetirementAfterGroupingReportRejection(t, f.s, first)
				return
			}
			if scenario == "ordinal_two" {
				completeBacklogStep(t, f.s, first, runtimeapi.Result{Text: "Considering the next step."})
				first = claimBacklogStep(t, f.s, "po_followup")
			}
			if scenario == "no_direct_assignment" {
				if err := f.s.write(func(tx *sql.Tx) error {
					if _, err := tx.Exec("DELETE FROM direct_root_children WHERE parent_task_id=?", assignment.Task); err != nil {
						return err
					}
					_, err := tx.Exec("DELETE FROM direct_root_assignments WHERE task_id=?", assignment.Task)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "private_blocker" {
				if err := f.s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, first.Agent, "operator", "A private task note.", first.Project, first.Task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			completeBacklogStep(t, f.s, first, mixed)
			completeBacklogStep(t, f.s, first, mixed)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic=?", first.ID, rejectedRule)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM task_holds WHERE task_id=?", assignment.Task)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM messages WHERE sender=? AND recipient='root' AND text=?", first.Agent, progressAction.Body)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_plan_row_retirements")
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
			if scenario == "ordinal_two" || scenario == "no_direct_assignment" {
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_retirement_group_corrections")
				rootTurn := claimBacklogStep(t, f.s, "task_blocked")
				if rootTurn.Task != "" || !strings.Contains(rootTurn.Request.Instructions, holdAction.Body) {
					t.Fatal("late exhausted grouping did not deliver permitted blocker to Root")
				}
				return
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_retirement_group_corrections WHERE rejected_job_id=?", first.ID)
			if scenario == "newer_parent_job" {
				// Represent a later authorized parent turn that committed while the
				// correction was waiting. It supersedes the older proposed wake.
				if _, err := f.s.db.Exec("INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'po_continue','completed',X'7B7D',0)",
					newID(), first.Agent, first.Project, first.Task, first.Source); err != nil {
					t.Fatal(err)
				}
				if got, err := f.s.claim(nil); err != nil || got != nil {
					t.Fatalf("superseded correction claimed: %+v %v", got, err)
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs j JOIN po_retirement_group_corrections c ON c.source_id=j.source_id WHERE j.status='completed' AND j.diagnostic LIKE 'Planning correction authority changed%'")
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
				return
			}
			next := claimBacklogStep(t, f.s, "po_followup")
			if next.Task != assignment.Task || !strings.Contains(next.Request.Instructions, correctionText) {
				t.Fatal("corrective turn missing original assignment and no-apply framing")
			}
			if scenario == "report_rejection" {
				requireRetirementAfterGroupingReportRejection(t, f.s, next)
				return
			}
			if scenario == "uncertain_preapply" {
				if err := f.s.disposition(next.ID, "uncertain", correctionPreapplyShapeReason, 0); err != nil {
					t.Fatal(err)
				}
				supervisor := claimBacklogStep(t, f.s, "task_blocked")
				if supervisor.Task != "" || !strings.Contains(supervisor.Request.Instructions, "native effects remain uncertain") {
					t.Fatal("native pre-apply grouping failure was not reported as uncertain")
				}
				completeBacklogStep(t, f.s, supervisor, runtimeapi.Result{Text: "The outcome remains uncertain."})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", next.ID)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", correctionPreapplyReportKey(next.ID))
				return
			}
			if scenario == "different_failure" || scenario == "private_blocker" {
				bad := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Recipient: "foreign", Body: "Invalid recipient."}}}
				completeBacklogStep(t, f.s, next, bad)
				supervisor := claimBacklogStep(t, f.s, "task_blocked")
				hasBlocker := strings.Contains(supervisor.Request.Instructions, holdAction.Body)
				if supervisor.Task != "" || hasBlocker != (scenario == "different_failure") {
					t.Fatalf("unexpected blocker projection for %s", scenario)
				}
				completeBacklogStep(t, f.s, supervisor, runtimeapi.Result{Text: "The planning correction was rejected."})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text='The planning correction was rejected.'")
				return
			}
			if scenario == "hold_progress" {
				completeBacklogStep(t, f.s, next, runtimeapi.Result{Actions: []runtimeapi.Action{holdAction, progressAction}})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'", assignment.Task)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=? AND m.recipient='root' AND m.text=?", assignment.Task, progressAction.Body)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
				return
			}
			if scenario == "repeat" {
				completeBacklogStep(t, f.s, next, mixed)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_retirement_group_corrections")
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running')", assignment.Task)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", "retirement-grouping:"+next.ID)
				completeBacklogStep(t, f.s, next, mixed)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked' AND status='pending' AND task_id IS NULL")
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=(SELECT id FROM jobs WHERE task_id=? ORDER BY rowid DESC LIMIT 1) AND id=?", assignment.Task, next.ID)
				if err := f.s.write(func(tx *sql.Tx) error {
					eligible, err := f.s.continuationEligible(tx, assignment.Task, "assigned")
					if err == nil && !eligible {
						t.Fatal("taskless Root wake masked exact parent continuation")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				assessment := claimBacklogStep(t, f.s, "task_blocked")
				started := false
				report := "No actions applied from the rejected correction; retirement needs a separate result."
				runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
					if !req.CorrectionPreapplyReport || req.TaskID != "" || len(req.Context) != 0 || !strings.Contains(req.Instructions, next.ID) ||
						(hold && !strings.Contains(req.Instructions, "A hold may accompany report_progress")) {
						t.Fatal("Root got extra authority or missed the exact failed correction")
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: report}, nil
				})
				if err := f.s.runJob(context.Background(), runner, assessment); err != nil || !started {
					t.Fatalf("bound Root assessment did not start: %v", err)
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text=?", report)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE status IN ('pending','submitted','running')")
				return
			}
			completeBacklogStep(t, f.s, next, runtimeapi.Result{Actions: []runtimeapi.Action{dispatch}})
			child := claimBacklogStep(t, f.s, "work")
			started := false
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Independent fixture started and checked."}, nil
			})
			if err := f.s.runJob(context.Background(), runner, child); err != nil || !started {
				t.Fatalf("fresh dispatch did not start: %v", err)
			}
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_plan_row_retirements")
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
		})
	}
}

func requireRetirementAfterGroupingReportRejection(t *testing.T, s *Service, rejected job) {
	t.Helper()
	completeBacklogStep(t, s, rejected, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "All done."}}})
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic=?", rejected.ID, planReportRejection)
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM po_plan_retirement_corrections WHERE failed_job_id=?", rejected.ID)
	waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked' AND status='pending'")
	next := claimBacklogStep(t, s, "po_followup")
	if !next.Request.PlanRetirementOnly {
		t.Fatal("existing report-rejection retirement correction was preempted")
	}
}
