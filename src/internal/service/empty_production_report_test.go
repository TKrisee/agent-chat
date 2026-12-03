//go:build codexruntime

package service

import (
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestEmptyProductionReportCorrection(t *testing.T) {
	for _, scenario := range []string{"dispatch", "progress", "repeat_private", "stale"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer func() { _ = f.s.Close() }()
			if code := postBacklogIntake(f.s, newID(), "Complete the authorized fixture scope."); code != 201 {
				t.Fatal(code)
			}
			rootTurn := claimBacklogStep(t, f.s, "operator_message")
			runDecisionAssignmentFixture(t, f, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "delegate", Project: "alpha", Title: "Build fixture output", Body: "Deliver a scoped fixture output using reviewed worker evidence.",
			}}, Attachments: []runtimeapi.Attachment{}})
			assignment := claimBacklogStep(t, f.s, "assignment")
			const private = "PRIVATE operator task note"
			if scenario == "repeat_private" {
				if err := f.s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, f.po, "operator", private, "alpha", assignment.Task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			premature := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Recipient: root, Body: "Unproven completion " + private}}, Attachments: []runtimeapi.Attachment{}}
			runDecisionAssignmentFixture(t, f, assignment, premature)
			if d := jobDiagnostic(t, stallFixture{fastHandoffE2E: f}, assignment.ID); d != invalidEmptyProductionReport.Error() {
				t.Fatal(d)
			}
			opts := f.s.opts
			if err := f.s.Close(); err != nil {
				t.Fatal(err)
			}
			var err error
			f.s, err = Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err = f.s.write(func(tx *sql.Tx) error { return f.s.reconcileAfterCompletion(tx, "alpha") }); err != nil {
					t.Fatal(err)
				}
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_empty_production_corrections WHERE rejected_job_id=?", assignment.ID)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", assignment.Task)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM messages WHERE recipient='operator' AND (text LIKE '%invalid runtime result:%' OR text LIKE '%PRIVATE operator task note%')")
			if scenario == "stale" {
				if _, err = f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
					t.Fatal(err)
				}
				next, err := f.s.claim(nil)
				if err != nil || next != nil {
					t.Fatalf("stale correction started: %v %v", next, err)
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs j JOIN po_empty_production_corrections c ON c.source_id=j.source_id WHERE j.status='completed' AND j.diagnostic LIKE 'Production correction authority changed%'")
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE kind='task_blocked'")
				return
			}
			correction := claimBacklogStep(t, f.s, "po_followup")
			if correction.Task != assignment.Task || !strings.Contains(correction.Request.Instructions, "one correction for the original production report") {
				t.Fatal("correction lost scope or guidance")
			}
			switch scenario {
			case "dispatch":
				runDecisionAssignmentFixture(t, f, correction, runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: "queue_work_item", Recipient: f.worker, Title: "Write verified fixture", Body: "Produce the authorized fixture output.", PlanKey: "fixture",
				}}, Attachments: []runtimeapi.Attachment{}})
				if d := jobDiagnostic(t, stallFixture{fastHandoffE2E: f}, correction.ID); d != "" {
					t.Fatal(d)
				}
				child := claimBacklogStep(t, f.s, "work")
				runDecisionAssignmentFixture(t, f, child, runtimeapi.Result{Text: "Fixture worker execution finished.", Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{}})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM job_attempt_timing WHERE job_id=? AND invoked_at IS NOT NULL", child.ID)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_work_items WHERE parent_task_id=? AND child_task_id=?", assignment.Task, child.Task)
			case "progress":
				runDecisionAssignmentFixture(t, f, correction, runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: "report_progress", Recipient: root, Body: "The available evidence supports option B; implementation remains open.",
				}}, Attachments: []runtimeapi.Attachment{}})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=? AND m.sender=? AND m.recipient='root'", assignment.Task, f.po)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", assignment.Task)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running','uncertain')", assignment.Task)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE kind='task_blocked'")
				if code := postContinuationID(f.s, assignment.Task, "Continue the already authorized production scope.", newID()); code != 202 {
					t.Fatalf("explicit continuation after delivered progress: %d", code)
				}
				next := claimBacklogStep(t, f.s, "po_continue")
				if next.Task != assignment.Task {
					t.Fatal("explicit continuation did not preserve the production assignment")
				}
			case "repeat_private":
				runDecisionAssignmentFixture(t, f, correction, premature)
				rootReport := claimBacklogStep(t, f.s, "task_blocked")
				if rootReport.Task != "" || !rootReport.Request.CorrectionPreapplyReport || strings.Contains(rootReport.Request.Instructions, private) ||
					len(rootReport.Request.Context) != 0 || !strings.Contains(rootReport.Request.Instructions, correction.ID) {
					t.Fatal("Root got private content or lost exact taskless correction ownership")
				}
				const receipt = "The production report was rejected and no work was recorded."
				runDecisionAssignmentFixture(t, f, rootReport, runtimeapi.Result{Text: receipt, Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{}})
				for i := 0; i < 2; i++ {
					if err = f.s.write(func(tx *sql.Tx) error { return f.s.reconcileAfterCompletion(tx, "alpha") }); err != nil {
						t.Fatal(err)
					}
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text=?", receipt)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", correctionPreapplyReportKey(emptyProductionRootClass+correction.ID))
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", assignment.Task)
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_empty_production_corrections WHERE rejected_job_id=?", assignment.ID)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='assigned'", assignment.Task)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", assignment.Task)
		})
	}
}
