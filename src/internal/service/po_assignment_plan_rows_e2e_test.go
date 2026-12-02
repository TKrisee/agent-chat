package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestOrdinaryPlanUsesExactKeysAndIsolatesMalformedRows(t *testing.T) {
	f := newFastHandoffE2E(t)
	var workerName string
	if err := f.s.db.QueryRow(`SELECT name FROM agents WHERE id=?`, f.worker).Scan(&workerName); err != nil {
		t.Fatal(err)
	}
	newWork := func(key, recipient string, dependencies ...string) runtimeapi.Action {
		return runtimeapi.Action{Type: "queue_work_item", PlanKey: key, Recipient: recipient, Title: "Same display title", Body: "Return task-scoped evidence.", DependsOn: dependencies}
	}
	prerequisite := newWork("Needs retained reference", f.worker)
	prerequisite.PlanBlockedReason = "Await the approved source revision."
	foreign := newWork("foreign scope", f.worker)
	foreign.Project = "foreign"
	badField := newWork("invalid staffing field", f.worker)
	badField.Model = "not-a-work-field"
	var assignments atomic.Int32
	release := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Deliver the fixture plan", Body: "Use only the exact authorized workers and work items."}}}, nil
		case "assignment":
			assignments.Add(1)
			if !req.InitialProjectPlan {
				return runtimeapi.Result{}, fmt.Errorf("expected authenticated plan capability")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Title: workerName}, {Type: "create_worker", Title: workerName},
				newWork("Deferred Stage", f.worker, "First  Stage"),
				newWork("First  Stage", f.worker),
				newWork("Wrong case", f.worker, "first  Stage"),
				newWork("Wrong spaces", f.worker, "First Stage"),
				newWork("Repeated dependency", f.worker, "First  Stage", "First  Stage"),
				newWork("Invalid key ", f.worker), newWork("", f.worker), newWork("Invalid\tkey", f.worker),
				newWork("Shared Key", f.worker), newWork("Shared Key", f.worker),
				newWork("Ambiguous prerequisite", f.worker, "Shared Key"),
				newWork("Cycle A", f.worker, "Cycle B"), newWork("Cycle B", f.worker, "Cycle A"),
				newWork("Ambiguous worker", workerName), newWork("Blocked after ambiguity", f.worker, "Ambiguous worker"),
				foreign, badField, prerequisite,
			}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return runtimeapi.Result{Text: "Task-scoped evidence."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Exact receipt accepted."}}}, nil
		default:
			return runtimeapi.Result{Text: "Await any genuine prerequisites."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	_ = sendProjectPlanRequest(t, f.s, "Please deliver the fixture under the current authorization.")
	waitProjectPlanCount(t, f.s, 20, `SELECT count(*) FROM po_assignment_plan_rows`)
	waitProjectPlanCount(t, f.s, 18, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='blocked' AND reason<>''`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Deferred Stage' AND status='pending' AND reason='Awaiting required work: First  Stage'`)
	waitProjectPlanCount(t, f.s, 5, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key LIKE '#row-%' AND status='blocked'`)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key IN ('Wrong case','Wrong spaces') AND reason LIKE '%does not exist in this plan%'`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Ambiguous prerequisite' AND reason LIKE '%is ambiguous%'`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Ambiguous worker' AND reason LIKE 'Worker name is ambiguous%'`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='Blocked after ambiguity' AND reason LIKE '%cannot be scheduled%'`)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key IN ('Cycle A','Cycle B') AND status='blocked'`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows r JOIN jobs j ON j.id=r.plan_job_id
        JOIN tasks t ON t.id=j.task_id WHERE r.item_key='Needs retained reference' AND r.status='blocked'
        AND r.reason='Await the approved source revision.' AND r.child_task_id IS NULL AND t.status='assigned'`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE kind='work'`)
	close(release)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM po_assignment_plan_rows r JOIN jobs w ON w.task_id=r.child_task_id AND w.kind='work' JOIN workflow_notices n ON n.event_key='start:'||w.id WHERE r.item_key IN ('First  Stage','Deferred Stage')`)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM jobs WHERE kind='work'`)
	if assignments.Load() != 1 {
		t.Fatalf("PO assignment executed %d times", assignments.Load())
	}
}
