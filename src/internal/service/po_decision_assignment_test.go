//go:build codexruntime

package service

import (
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestDecisionOnlyAssignment(t *testing.T) {
	for _, scenario := range []string{"decision", "direct", "production", "dispatch", "hold", "stale_goal", "pending_approval", "attachments", "mixed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			if code := postBacklogIntake(f.s, newID(), "Ask the operator which coordination choice they prefer."); code != 201 {
				t.Fatal(code)
			}
			rootTurn := claimBacklogStep(t, f.s, "operator_message")
			delegation := "delegate_decision"
			if scenario == "production" {
				delegation = "delegate"
			}
			runNative(t, stallFixture{fastHandoffE2E: f}, rootTurn, runtimeapi.Result{Attachments: []runtimeapi.Attachment{}, Actions: []runtimeapi.Action{{
				Type: delegation, Project: "alpha", Title: "Coordination decision", Body: "Find out the preferred choice and tell Root.",
			}}})
			assignment := claimBacklogStep(t, f.s, "assignment")
			decided := assignment
			if scenario != "direct" {
				completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: "request_approval", Project: "alpha", Title: "Choose the coordination route", Body: "Choose A or B.",
				}}})
				var approval string
				if err := f.s.db.QueryRow("SELECT id FROM approvals WHERE task_id=? AND status='pending'", assignment.Task).Scan(&approval); err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"approved","note":"B"}`))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(response, request)
				if response.Code != 200 {
					t.Fatalf("approve %d %v", response.Code, response.Body)
				}
				decided = claimBacklogStep(t, f.s, "approval_approved")
			}
			const report = "The operator chose B."
			action := runtimeapi.Action{Type: "report", Recipient: root, Body: report}
			if scenario == "dispatch" {
				action = runtimeapi.Action{Type: "queue_work_item", Recipient: f.worker, Title: "Unexpected output", Body: "Produce project work."}
			}
			if scenario == "stale_goal" {
				if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "hold" {
				if err := f.s.write(func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
                     VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, decided.ID, assignment.Task, f.po, assignment.Source, decided.Source)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "pending_approval" {
				if _, err := f.s.db.Exec("INSERT INTO approvals VALUES (?,'alpha',?,?, 'Other decision', 'Await input', 'pending')", newID(), assignment.Task, f.po); err != nil {
					t.Fatal(err)
				}
			}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{action}, Attachments: []runtimeapi.Attachment{}}
			if scenario == "mixed" {
				result.Actions = append(result.Actions, runtimeapi.Action{Type: "report_progress", Recipient: root, Body: "Additional action."})
			}
			if scenario == "attachments" {
				result.Attachments = []runtimeapi.Attachment{{Path: "fictional.txt", Name: "fictional.txt", MediaType: "text/plain"}}
				completeBacklogStep(t, f.s, decided, result)
			} else {
				runNative(t, stallFixture{fastHandoffE2E: f, parent: assignment.Task}, decided, result)
			}

			diagnostic := jobDiagnostic(t, stallFixture{fastHandoffE2E: f}, decided.ID)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", assignment.Task)
			if scenario != "decision" && scenario != "direct" {
				if diagnostic == "" || (scenario == "production" && !strings.Contains(diagnostic, "task owner or status changed")) {
					t.Fatal(diagnostic)
				}
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", assignment.Task)
				return
			}
			if diagnostic != "" {
				t.Fatal(diagnostic)
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='completed'", assignment.Task)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_task_reports r JOIN messages m ON m.id=r.message_id WHERE r.task_id=? AND m.sender=? AND m.recipient='root' AND m.text=?", assignment.Task, f.po, report)
			next := claimBacklogStep(t, f.s, "project_report")
			if next.Agent != root || next.Task != assignment.Task {
				t.Fatal("Root report lost task provenance")
			}
		})
	}
}
