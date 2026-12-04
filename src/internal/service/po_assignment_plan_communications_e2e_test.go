package service

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryLargePlanIsolatesOptionalCommunications(t *testing.T) {
	s := openTest(t, t.TempDir())
	const project = "coordination"
	const validReply = "An explicitly scoped group response."
	const progress = "Private progress for Root."
	priorGroup := newID()
	var assignments atomic.Int32
	releaseWorkers := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_project", Project: project, Title: "Deliver authorized fixture work", Body: "Staff and dispatch all independent ready work."},
				{Type: "set_project_goal", Project: project, Body: "Deliver the fixture work."},
			}}, nil
		case "assignment":
			assignments.Add(1)
			if !req.InitialProjectPlan {
				return runtimeapi.Result{}, fmt.Errorf("expected the ordinary typed plan capability")
			}
			// Supply a public message already in this project for the reply check.
			// This fixture establishes history without dispatching another turn.
			var privateParent string
			if err := s.write(func(tx *sql.Tx) error {
				if err := tx.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, req.ID).Scan(&privateParent); err != nil {
					return err
				}
				return addMessage(tx, priorGroup, operator, groupPrefix+project, "operator", "Please acknowledge this public coordination note.", project, "")
			}); err != nil {
				return runtimeapi.Result{}, err
			}
			actions := []runtimeapi.Action{
				{Type: "post_group", Body: "This omitted the required project."},
				{Type: "post_group", Project: project, ReplyTo: priorGroup, Body: validReply},
				{Type: "post_group", Project: project, ReplyTo: privateParent, Body: "This may not reply to a private message."},
				{Type: "send_operator_previews"},
				{Type: "report_progress", Body: progress},
			}
			for i := range 11 {
				actions = append(actions, runtimeapi.Action{Type: "create_worker", Title: fmt.Sprintf("Role-%02d", i)})
			}
			for i := range 37 {
				action := runtimeapi.Action{
					Type: "queue_work_item", Title: fmt.Sprintf("Fixture outcome %d", i), Body: "Deliver the scoped fixture evidence.",
					Recipient: fmt.Sprintf("Role-%02d", i%11), PlanKey: fmt.Sprintf("item-%02d", i),
					ExternalIssueSource: "tracker:fixture", ExternalIssueID: fmt.Sprintf("issue-%02d", i%17), ExternalIssueRole: fmt.Sprintf("role-%d", i/17),
				}
				if i >= 27 {
					action.PlanBlockedReason = "The required source is unavailable."
				}
				if i >= 15 {
					action.DependsOn = []string{fmt.Sprintf("item-%02d", (i-15)%15)}
				}
				actions = append(actions, action)
			}
			return runtimeapi.Result{Actions: actions}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			select {
			case <-releaseWorkers:
			case <-ctx.Done():
			}
			return runtimeapi.Result{Text: "Fixture evidence complete."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact receipt."}}}, nil
		case "po_review_batch":
			var actions []runtimeapi.Action
			for _, item := range req.ReviewBatch {
				actions = append(actions, runtimeapi.Action{Type: "accept_result", Task: item.TaskID}, runtimeapi.Action{Type: "report", Task: item.TaskID, Body: "Accepted exact receipt."})
			}
			return runtimeapi.Result{Actions: actions}, nil
		default:
			return runtimeapi.Result{Text: "Wait for remaining prerequisites."}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	_ = sendProjectPlanRequest(t, s, "Create the project and deliver its existing authorized work.")
	waitProjectPlanCount(t, s, 11, `SELECT count(*) FROM agents WHERE project_id=? AND role='worker'`, project)
	waitProjectPlanCount(t, s, 17, `SELECT count(*) FROM project_tracked_issues WHERE project_id=?`, project)
	waitProjectPlanCount(t, s, 48, `SELECT count(*) FROM po_assignment_plan_rows`)
	waitProjectPlanCount(t, s, 10, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='blocked' AND reason='The required source is unavailable.'`)
	waitProjectPlanCount(t, s, 12, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='pending' AND reason LIKE 'Awaiting required work:%'`)
	waitProjectPlanCount(t, s, 3, `SELECT count(*) FROM po_assignment_plan_communications WHERE status='rejected' AND reason<>''`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_communications WHERE source_index=0 AND status='rejected' AND reason LIKE '%group post outside project scope%'`)
	waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_assignment_plan_communications WHERE status='applied'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM message_replies r JOIN messages m ON m.id=r.message_id WHERE r.parent_id=? AND m.room_id=? AND m.text=?`, priorGroup, groupPrefix+project, validReply)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.text=? AND m.recipient=?`, progress, root)
	waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM messages WHERE text IN ('This omitted the required project.','This may not reply to a private message.')`)
	close(releaseWorkers)
	// This wait includes serialized prerequisite reviews and subsequent worker starts.
	waitProjectPlanCountWithin(t, s, 30*time.Second, 27, `SELECT count(*) FROM workflow_notices n JOIN jobs w ON n.event_key='start:'||w.id AND w.kind='work' JOIN po_assignment_plan_rows r ON r.child_task_id=w.task_id`)
	waitProjectPlanCount(t, s, 27, `SELECT count(*) FROM jobs WHERE kind='work'`)
	if assignments.Load() != 1 {
		t.Fatalf("first PO assignment was executed %d times", assignments.Load())
	}
}
