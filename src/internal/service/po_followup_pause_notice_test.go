package service

import (
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPOFollowupPauseNotice(t *testing.T) {
	for _, scenario := range []string{"public_title", "private_no_root", "private_root_queued"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			if code := postBacklogIntake(f.s, newID(), "Complete the authorized fixture scope."); code != 201 {
				t.Fatal(code)
			}
			kind, title := "delegate", "Review fixture output"
			private := scenario != "public_title"
			if private {
				kind, title = "delegate_decision", "Private review title"
			}
			completeBacklogStep(t, f.s, claimBacklogStep(t, f.s, "operator_message"), runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: kind, Project: "alpha", Title: title, Body: "Review the existing fixture and report the next safe step.",
			}}})
			assignment := claimBacklogStep(t, f.s, "assignment")
			if err := f.s.write(func(tx *sql.Tx) error {
				if private {
					return addMessage(tx, newID(), operator, f.po, "operator", "PRIVATE review detail", "alpha", assignment.Task)
				}
				return addMessage(tx, newID(), f.po, groupPrefix+"alpha", "po", title, "alpha", assignment.Task)
			}); err != nil {
				t.Fatal(err)
			}
			completeBacklogStep(t, f.s, assignment, runtimeapi.Result{})
			completeBacklogStep(t, f.s, claimBacklogStep(t, f.s, "po_followup"), runtimeapi.Result{})
			last := claimBacklogStep(t, f.s, "po_followup")
			result := runtimeapi.Result{}
			rooted := scenario == "private_root_queued"
			if rooted {
				result.Actions = []runtimeapi.Action{{Type: "report_progress", Recipient: root, Body: "A verified prerequisite is missing."}}
			}
			completeBacklogStep(t, f.s, last, result)
			view, err := f.s.state()
			if err != nil {
				t.Fatal(err)
			}
			var public, operatorNotice string
			for _, m := range view.Messages {
				if m.RoomID == groupPrefix+"alpha" && strings.Contains(m.Text, "automatic follow-ups ended") {
					public = m.Text
				}
				if m.RoomID == directRoom(operator, root) && m.Sender == "service" && m.Task == assignment.Task && strings.Contains(m.Text, "automatic follow-ups ended") {
					operatorNotice = m.Text
				}
			}
			switch scenario {
			case "public_title":
				const want = `The project owner's automatic follow-ups ended, so "Review fixture output" is paused. Any recorded work is still saved. See the task in the work panel.`
				if public != want || operatorNotice != "" {
					t.Fatalf("public notice %q, private %q", public, operatorNotice)
				}
			case "private_no_root":
				const want = "The project owner's automatic follow-ups ended, so a decision check is paused. Any recorded work is still saved. See the private notice in your Root conversation."
				if public != want || !strings.Contains(operatorNotice, title) || !strings.Contains(operatorNotice, "No Root follow-up was scheduled.") || strings.Contains(operatorNotice, "PRIVATE review detail") {
					t.Fatalf("group=%q private=%q", public, operatorNotice)
				}
			case "private_root_queued":
				const want = "The project owner's automatic follow-ups ended, so a decision check is paused. Any recorded work is still saved. Root has a follow-up queued."
				if public != want || operatorNotice != "" {
					t.Fatalf("group=%q private=%q", public, operatorNotice)
				}
			}
			rootJobs := 0
			if rooted {
				rootJobs = 1
			}
			waitProjectPlanCount(t, f.s, rootJobs, "SELECT count(*) FROM jobs WHERE agent_id='root' AND task_id=? AND kind='task_blocked' AND status='pending'", assignment.Task)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", "blocked:"+last.ID)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='blocked'", assignment.Task)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", assignment.Task)
		})
	}
}
