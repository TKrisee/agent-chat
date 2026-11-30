package service

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryChildReceiptReviewIsolatesPlanningExtras(t *testing.T) {
	for _, mode := range []string{"valid_receipt_pair", "missing_report"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			const project = "receipt-review"
			const receipt = "Original worker supplied task-scoped evidence."
			const progress = "The exact source evidence was reviewed."
			var originalWork, corrections atomic.Int32
			correction := make(chan runtimeapi.Request, 1)
			releaseCorrection := make(chan struct{})
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				accept := runtimeapi.Action{Type: "accept_result"}
				report := runtimeapi.Action{Type: "report", Body: "Accepted the exact source evidence."}
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "create_project", Project: project, Title: "Deliver the fixture", Body: "Deliver the authorized fixture and review its evidence."},
						{Type: "set_project_goal", Project: project, Body: "Deliver the authorized fixture."},
					}}, nil
				case "assignment":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "create_worker", Title: "Original"}, {Type: "create_worker", Title: "Independent"},
						{Type: "queue_work_item", PlanKey: "source", Title: "Produce source evidence", Recipient: "Original", Body: "Produce the original source evidence exactly once."},
						{Type: "queue_work_item", PlanKey: "dependent", DependsOn: []string{"source"}, Title: "Use accepted source", Recipient: "Independent", Body: "Use the accepted source evidence."},
					}}, nil
				case "work":
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					if strings.Contains(req.Instructions, "Produce the original source evidence exactly once.") {
						originalWork.Add(1)
						return runtimeapi.Result{Text: receipt}, nil
					}
					return runtimeapi.Result{Text: "Independent task-scoped evidence."}, nil
				case "review":
					for _, m := range req.Context {
						if m.Role != "worker" || m.Text != receipt {
							continue
						}
						note := runtimeapi.Action{Type: "report_progress", Body: progress}
						malformed := runtimeapi.Action{Type: "queue_work_item", Recipient: "Independent", Title: "Invalid routing", Body: "Independent work.", Model: "fake-requested-model", Provider: "fake-provider", Effort: "high"}
						if mode == "missing_report" {
							return runtimeapi.Result{Actions: []runtimeapi.Action{accept, note, malformed}}, nil
						}
						missingWorker := runtimeapi.Action{Type: "queue_work_item", Recipient: "Unavailable", Title: "Unknown worker", Body: "Independent work."}
						validWork := runtimeapi.Action{Type: "queue_work_item", Recipient: "Independent", Title: "Authorized extra", Body: "Complete independently authorized work."}
						return runtimeapi.Result{Actions: []runtimeapi.Action{accept, malformed, note, report, missingWorker, validWork}}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{accept, report}}, nil
				case "po_followup":
					if !req.ChildReceiptOnly {
						return runtimeapi.Result{Text: "Await any other authorized work."}, nil
					}
					corrections.Add(1)
					correction <- req
					select {
					case <-releaseCorrection:
					case <-ctx.Done():
						return runtimeapi.Result{}, ctx.Err()
					}
					for _, m := range req.Context {
						if m.Role == "worker" && m.Text == receipt {
							return runtimeapi.Result{Actions: []runtimeapi.Action{accept, report}}, nil
						}
					}
					return runtimeapi.Result{}, fmt.Errorf("correction did not retain the original receipt")
				default:
					return runtimeapi.Result{Text: "Await any other authorized work."}, nil
				}
			})
			stop := runTest(t, s, runner)
			defer stop()
			_ = sendProjectPlanRequest(t, s, "Create the fixture project and deliver its authorized work.")

			if mode == "missing_report" {
				select {
				case <-correction:
				case <-time.After(12 * time.Second):
					waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_child_receipt_corrections`)
					t.Fatal("exact receipt-only correction did not start")
				}
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE title='Produce source evidence' AND status='review'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='review' AND status='completed' AND diagnostic LIKE '%accept_result and report before independent planning%'`)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM po_child_review_extras`)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM messages WHERE text=?`, progress)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='work'`)
				close(releaseCorrection)
			} else {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_child_review_extras WHERE action_type='queue_work_item' AND status='rejected' AND reason LIKE '%model, provider, or reasoning effort%'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_child_review_extras WHERE action_type='queue_work_item' AND status='rejected' AND reason LIKE '%must identify one same-project worker%'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_child_review_extras WHERE action_type='queue_work_item' AND status='applied'`)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.text=? AND m.recipient=?`, progress, root)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks t ON t.id=j.task_id WHERE t.title='Authorized extra'`)
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks t JOIN accepted_task_reports r ON r.task_id=t.id WHERE t.title='Produce source evidence' AND t.status='completed'`)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks t ON t.id=j.task_id WHERE t.title='Use accepted source'`)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM tasks WHERE title IN ('Invalid routing','Unknown worker')`)
			if originalWork.Load() != 1 || corrections.Load() != map[string]int32{"valid_receipt_pair": 0, "missing_report": 1}[mode] {
				t.Fatalf("original worker starts=%d, receipt corrections=%d", originalWork.Load(), corrections.Load())
			}
		})
	}
}
