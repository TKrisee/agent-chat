package service

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestArtifactRejectionWakesOneScopedCorrection(t *testing.T) {
	for _, goal := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_goal", true: "active_goal"}[goal], func(t *testing.T) {
			s := openTest(t, t.TempDir())
			seen := make(chan string, 1)
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					actions := []runtimeapi.Action{{Type: "create_project", Project: "feedback", Title: "Evidence", Body: "Complete the authorized work."}}
					if goal {
						actions = append(actions, runtimeapi.Action{Type: "set_project_goal", Project: "feedback", Body: "Complete the authorized work."})
					}
					return runtimeapi.Result{Actions: actions}, nil
				case "assignment":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "feedback", Recipient: "Worker", Title: "Waiting work", Body: "Use the evidence.", PlanKey: "waiting", PlanBlockedReason: "Evidence is missing."}, {Type: "request_artifact", Project: "feedback", PlanKey: "wrong", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
				case "po_followup":
					seen <- req.Instructions
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_artifact", Project: "feedback", PlanKey: "wrong-again", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
				}
				return runtimeapi.Result{Text: "No action."}, nil
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Create the project and complete the scoped work.")
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_artifact_rejection_corrections`)
			instruction := <-seen
			if !strings.Contains(instruction, `plan key "wrong": Artifact request requires one unambiguous work row explicitly waiting for evidence.`) || !strings.Contains(instruction, "Other valid plan actions may have applied") {
				t.Fatalf("missing scoped correction feedback")
			}
			if strings.Count(instruction, `plan key "wrong":`) != 1 || strings.Count(instruction, artifactFeedbackStart) != 1 {
				t.Fatal("artifact feedback must use one removable carrier")
			}
			if !goal && !strings.Contains(instruction, "No active project goal is recorded") {
				t.Fatal("missing no-goal diagnostic")
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND status='completed'`)
			if err := s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_artifact_rejection_corrections`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("corrections=%d err=%v", n, err)
			}
		})
	}
}

func TestArtifactCorrectionAtOrdinalTwoRoutesUnresolvedToRoot(t *testing.T) {
	s := openTest(t, t.TempDir())
	var followups atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "feedback", Title: "Evidence", Body: "Complete the work."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Body: "Starting."}}}, nil
		case "po_followup":
			if followups.Add(1) == 1 {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_artifact", Project: "feedback", PlanKey: "wrong", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Body: "Still investigating."}}}, nil
		}
		return runtimeapi.Result{Text: "No action."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the project and complete the scoped work.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_artifact_rejection_corrections`)
	waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND status='completed'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN task_internal_wakes w ON w.source_id=j.source_id JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND j.agent_id='root' AND m.text='Still investigating.'`)
	if followups.Load() != 2 {
		t.Fatalf("followups=%d", followups.Load())
	}
}

func TestArtifactRejectionSkipsExistingFollowupIdentity(t *testing.T) {
	s := openTest(t, t.TempDir())
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "feedback", Title: "Evidence", Body: "Complete the work."}}}, nil
		case "assignment":
			if err := s.write(func(tx *sql.Tx) error {
				var assignment string
				if err := tx.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, req.ID).Scan(&assignment); err != nil {
					return err
				}
				source := newID()
				if err := addMessage(tx, source, "service", req.AgentID, "system", "Earlier follow-up identity.", req.ProjectID, req.TaskID); err != nil {
					return err
				}
				_, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, req.ID, assignment)
				return err
			}); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_artifact", Project: "feedback", PlanKey: "wrong", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
		}
		return runtimeapi.Result{Text: "No action."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the project and complete the scoped work.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_communications WHERE status='rejected' AND action_type='request_artifact'`)
	if err := s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_artifact_rejection_corrections`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("corrections=%d err=%v", n, err)
	}
}

func TestArtifactRejectionDoesNotWakeAfterLaterWork(t *testing.T) {
	s := openTest(t, t.TempDir())
	release := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "feedback", Title: "Evidence", Body: "Complete the work."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Worker"}, {Type: "queue_work_item", Project: "feedback", Recipient: "Worker", Title: "Ready work", Body: "Complete independent work.", PlanKey: "ready"}, {Type: "request_artifact", Project: "feedback", PlanKey: "wrong", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			<-release
			return runtimeapi.Result{Text: "Work complete."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case "po_followup":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "Await next direction."}}}, nil
		}
		return runtimeapi.Result{Text: "No action."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the project and complete the scoped work.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_communications WHERE status='rejected' AND action_type='request_artifact'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='work' AND status='running'`)
	close(release)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND status='completed'`)
	if err := s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_artifact_rejection_corrections`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale corrections=%d err=%v", n, err)
	}
}
