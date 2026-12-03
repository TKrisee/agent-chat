package service

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootHoldOverlengthDecisionGetsOneReadOnlyAssessment(t *testing.T) {
	for _, mode := range []string{"current", "question delivered", "hold changed", "owner changed", "wrong project", "attempted action", "attempted approval"} {
		t.Run(mode, func(t *testing.T) {
			s, task, po, worker := continuationFixture(t)
			defer s.Close()
			assigned := activeAssignment(t, s, task, po)
			err := s.complete(assigned, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "hold_task", Project: "alpha", Recipient: root, Body: "Identify the app-held prerequisite.",
			}}}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			rejected, err := s.claim(nil)
			if err != nil || rejected == nil || rejected.Kind != "task_blocked" {
				t.Fatalf("Root escalation %+v, %v", rejected, err)
			}
			action := runtimeapi.Action{Type: "resolve_hold", Project: "alpha", Task: task,
				Body: "SUPERSEDED PROPOSAL " + strings.Repeat("é", 2050)}
			if mode == "wrong project" {
				action.Project = "unrelated"
			}
			if err = s.complete(*rejected, runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf(rootHoldDecisionTooLong, len(action.Body))
			if mode == "wrong project" {
				want = legacyRootHoldDecisionDiagnostic
			}
			var diagnosis string
			if err = s.db.QueryRow("SELECT diagnostic FROM jobs WHERE id=?", rejected.ID).Scan(&diagnosis); err != nil || !strings.HasSuffix(diagnosis, want) {
				t.Fatalf("diagnostic %q, %v", diagnosis, err)
			}
			if mode == "wrong project" {
				var recoveries int
				if err = s.db.QueryRow("SELECT count(*) FROM root_hold_evidence_assessments").Scan(&recoveries); err != nil || recoveries != 0 {
					t.Fatalf("unrelated result recovery count %d, %v", recoveries, err)
				}
				return
			}
			if err = s.write(func(tx *sql.Tx) error { return s.reconcileRootHoldEvidence(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
			var jobID string
			if err = s.db.QueryRow(`SELECT job_id FROM root_hold_evidence_assessments WHERE hold_job_id=? AND prior_job_id=?`,
				assigned.ID, rejected.ID).Scan(&jobID); err != nil {
				t.Fatal(err)
			}
			assessment, err := s.claim(nil)
			if err != nil || assessment == nil || assessment.ID != jobID || assessment.Kind != runtimeapi.LocalHoldAnswerAssessmentKind {
				t.Fatalf("assessment %+v, %v", assessment, err)
			}
			context := assessment.Request.Context[0].Text
			if !strings.HasPrefix(context, "App evidence captured at ") || !strings.Contains(context, rejected.Source) || !strings.Contains(context, "Identify the app-held prerequisite.") || strings.Contains(context, "SUPERSEDED PROPOSAL") {
				t.Fatalf("assessment evidence %q", context)
			}
			switch mode {
			case "question delivered":
				_, err = s.db.Exec("UPDATE task_holds SET root_message_id=? WHERE job_id=?", rejected.Source, assigned.ID)
			case "hold changed":
				_, err = s.db.Exec("UPDATE task_holds SET status='resolved' WHERE job_id=?", assigned.ID)
			case "owner changed":
				_, err = s.db.Exec("UPDATE tasks SET owner_id=? WHERE id=?", worker, task)
			}
			if err != nil {
				t.Fatal(err)
			}
			result := runtimeapi.Result{Text: "A current prerequisite is still unmet."}
			if mode == "attempted action" {
				result.Actions = []runtimeapi.Action{{Type: "resolve_hold", Task: task, Project: "alpha", Body: "Do the work."}}
			}
			if mode == "attempted approval" {
				result.Actions = []runtimeapi.Action{{Type: "request_approval", Project: "alpha",
					Title: "Unexpected choice", Body: "Approve a decision the PO never supplied?"}}
			}
			if err = s.complete(*assessment, result, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var receipts int
			if err = s.db.QueryRow(`SELECT count(*) FROM root_hold_evidence_assessments x JOIN messages m ON m.id=x.output_id
				WHERE x.job_id=? AND m.sender='root' AND m.recipient='operator' AND m.task_id=?`, jobID, task).Scan(&receipts); err != nil {
				t.Fatal(err)
			}
			if (receipts == 1) != (mode == "current") {
				t.Fatalf("operator receipts %d", receipts)
			}
			var poReceipts int
			if err = s.db.QueryRow(`SELECT count(*) FROM root_hold_evidence_assessments x
				JOIN messages m ON m.id=x.po_output_id
				JOIN message_replies reply ON reply.message_id=m.id
				WHERE x.job_id=? AND m.sender='root' AND m.recipient=? AND m.room_id=? AND m.project_id='alpha'
				AND m.task_id=? AND reply.parent_id=? AND m.text = 'A current prerequisite is still unmet.'`,
				jobID, po, directRoom(root, po), task, rejected.Source).Scan(&poReceipts); err != nil {
				t.Fatal(err)
			}
			if (poReceipts == 1) != (mode == "current") {
				t.Fatalf("scoped PO receipts %d", poReceipts)
			}
			var decisions, cards int
			if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM root_hold_decisions WHERE task_id=?),
				(SELECT count(*) FROM approvals WHERE task_id=?)`, task, task).Scan(&decisions, &cards); err != nil || decisions != 0 || cards != 0 {
				t.Fatalf("hold decisions %d cards %d, %v", decisions, cards, err)
			}
			if mode != "current" {
				return
			}
			var heldTaskStatus string
			if err = s.db.QueryRow(`SELECT status FROM task_holds WHERE job_id=?`, assigned.ID).Scan(&heldTaskStatus); err != nil || heldTaskStatus != "active" {
				t.Fatalf("read-only assessment changed hold: %q, %v", heldTaskStatus, err)
			}
			if err = s.write(func(tx *sql.Tx) error {
				hold, _, err := s.activeTaskHold(tx, task)
				if err != nil {
					return err
				}
				// Exercise context for the ordinary, separately authorized continuation.
				return s.applyHoldResolution(tx, hold, "Separately authorized follow-through.", newID(), rejected.ID)
			}); err != nil {
				t.Fatal(err)
			}
			follow, err := s.claim(nil)
			if err != nil || follow == nil || follow.Kind != "po_followup" || follow.Agent != po {
				t.Fatalf("scoped continuation unavailable: %+v, %v", follow, err)
			}
			for _, message := range follow.Request.Context {
				if strings.Contains(message.Text, "A current prerequisite is still unmet.") {
					return
				}
			}
			t.Fatal("authorized continuation did not receive the scoped evidence")
		})
	}
}
