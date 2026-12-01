package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
)

func TestIsolatedDirectAssignmentStartsOnlyDisjointWorker(t *testing.T) {
	runIsolatedDirectAssignment(t, false)
}

func TestIsolatedDirectAssignmentDoesNotDuplicateAdmittedRow(t *testing.T) {
	runIsolatedDirectAssignment(t, true)
}

func runIsolatedDirectAssignment(t *testing.T, priorTaken bool) {
	c := newOutcomeCycle(t)
	defer c.f.s.Close()
	if _, err := c.f.s.db.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture uncertainty' WHERE id=?`, c.firstWake); err != nil {
		t.Fatal(err)
	}
	if _, err := c.f.s.db.Exec(`INSERT INTO project_tracked_issues VALUES('alpha','tracker:fixture','safe')`); err != nil {
		t.Fatal(err)
	}
	safeAction := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Safe evidence", Body: "Record the scoped evidence.", Recipient: c.worker, PlanKey: "safe", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "safe", ExternalIssueRole: "evidence"}
	var priorJob string
	var payload []byte
	if err := c.f.s.db.QueryRow(`SELECT j.id,j.result FROM po_assignment_plans p JOIN jobs j ON j.id=p.job_id WHERE p.parent_task_id=?`, c.f.task).Scan(&priorJob, &payload); err != nil {
		t.Fatal(err)
	}
	prior, err := decodePersistedResult(payload)
	if err != nil {
		t.Fatal(err)
	}
	index := len(prior.Actions)
	prior.Actions = append(prior.Actions, safeAction)
	payload, err = json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := planActionFingerprint(safeAction)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.f.s.db.Exec(`UPDATE jobs SET result=? WHERE id=?`, payload, priorJob); err != nil {
		t.Fatal(err)
	}
	if _, err = c.f.s.db.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason) VALUES(?,?,?,?,?,'pending','fixture waiting')`, priorJob, index, "safe", index, hash); err != nil {
		t.Fatal(err)
	}
	poStart := make(chan runtimeapi.Request, 1)
	workStart := make(chan runtimeapi.Request, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		switch r.Kind {
		case "operator_message":
			if _, e := c.f.s.db.Exec(`UPDATE po_assignment_plan_rows SET reason='' WHERE plan_job_id=? AND item_key='safe'`, priorJob); e != nil {
				return runtimeapi.Result{}, e
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "New bounded assignment", Body: "Inspect the independently authorized prerequisite."}}}, nil
		case "assignment":
			poStart <- r
			if len(r.IsolatedReadyActions) != 1 {
				return runtimeapi.Result{}, fmt.Errorf("expected one pinned ready row, got %d", len(r.IsolatedReadyActions))
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{r.IsolatedReadyActions[0], {Type: "queue_work_item", Project: "alpha", Title: "Overlapping evidence", Body: "Do not repeat.", Recipient: c.worker, PlanKey: "overlap", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "other"}}}, nil
		case "work":
			workStart <- r
			return runtimeapi.Result{Text: "evidence"}, nil
		default:
			return runtimeapi.Result{Text: "done"}, nil
		}
	})
	origin := sendProjectPlanRequest(t, c.f.s, "Please inspect the independent prerequisite and preserve all previous uncertainty.")
	for _, kind := range []string{"operator_message", "assignment"} {
		j, e := c.f.s.claim(nil)
		if e != nil || j == nil || j.Kind != kind {
			t.Fatalf("claim %s: job=%v error=%v", kind, j, e)
		}
		if priorTaken && kind == "assignment" {
			if _, e = c.f.s.db.Exec(`UPDATE po_assignment_plan_rows SET status='applied',child_task_id=? WHERE plan_job_id=? AND item_key='safe'`, c.oldChild, priorJob); e != nil {
				t.Fatal(e)
			}
		}
		if e = c.f.s.runJob(context.Background(), runner, *j); e != nil {
			t.Fatalf("run %s: %v", kind, e)
		}
	}
	if req := <-poStart; !req.IsolatedDirectAssignment || req.TechnicalHoldSelection || req.AllowTechnicalHoldResolution {
		t.Fatal("PO did not use the restricted isolated mode")
	}
	if priorTaken {
		var blocked, children int
		if e := c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id JOIN task_origins o ON o.task_id=p.parent_task_id WHERE o.message_id=? AND r.item_key='safe' AND r.status='blocked'),(SELECT count(*) FROM task_origins o JOIN po_work_items i ON i.parent_task_id=o.task_id WHERE o.message_id=?)`, origin, origin).Scan(&blocked, &children); e != nil || blocked != 1 || children != 0 {
			t.Fatalf("blocked=%d children=%d error=%v", blocked, children, e)
		}
		c.fenceIntact(t)
		return
	}
	workerJob, e := c.f.s.claim(nil)
	if e != nil || workerJob == nil || workerJob.Kind != "work" {
		t.Fatalf("claim worker: %v", e)
	}
	if e = c.f.s.runJob(context.Background(), runner, *workerJob); e != nil {
		t.Fatal(e)
	}
	if req := <-workStart; req.AgentID != c.worker {
		t.Fatalf("unexpected worker %s", req.AgentID)
	}
	waitProjectPlanCount(t, c.f.s, 1, `SELECT count(*) FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id JOIN task_origins o ON o.task_id=p.parent_task_id WHERE o.message_id=? AND r.item_key='overlap' AND r.status='blocked'`, origin)
	if err := c.f.s.Close(); err != nil {
		t.Fatal(err)
	}
	c.reopen(t)
	if err := c.f.s.write(func(tx *sql.Tx) error {
		if e := c.f.s.rehomeIsolatedDirectAssignments(tx, "alpha"); e != nil {
			return e
		}
		return c.f.s.rehomeIsolatedDirectAssignments(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	var markerCount int
	if err := c.f.s.db.QueryRow(`SELECT count(*) FROM isolated_direct_assignments m JOIN task_origins o ON o.task_id=m.task_id WHERE o.message_id=?`, origin).Scan(&markerCount); err != nil || markerCount != 1 {
		t.Fatalf("markers=%d: %v", markerCount, err)
	}
	tx, err := c.f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=(SELECT d.assignment_id FROM direct_root_assignments d JOIN task_origins o ON o.task_id=d.task_id WHERE o.message_id=?)`, origin))
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.decodeRequest(); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE direct_root_assignments SET goal_revision=? WHERE task_id=?`, newID(), raw.Task); err != nil {
		t.Fatal(err)
	}
	if bound, valid, e := validIsolatedDirectAssignment(tx, raw.job); e != nil || !bound || valid {
		t.Fatalf("stale authority bound=%v valid=%v error=%v", bound, valid, e)
	}
	if _, err = tx.Exec(`DELETE FROM po_independent_outcome_issues WHERE source_id=?`, c.firstWakeSource); err != nil {
		t.Fatal(err)
	}
	if ok, e := isolatedIssueAllowed(tx, raw.job, "tracker:fixture", "safe", ""); e != nil || ok {
		t.Fatalf("unmapped uncertain scope allowed=%v error=%v", ok, e)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	c.fenceIntact(t)
}

func TestIsolatedDirectAssignmentNoReadyRowReports(t *testing.T) {
	c := newOutcomeCycle(t)
	defer c.f.s.Close()
	if _, err := c.f.s.db.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture uncertainty' WHERE id=?`, c.firstWake); err != nil {
		t.Fatal(err)
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		if r.Kind == "operator_message" {
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Separate assignment", Body: "Review available authorized work."}}}, nil
		}
		if r.Kind == "assignment" {
			if !r.IsolatedDirectAssignment || len(r.IsolatedReadyActions) != 0 {
				return runtimeapi.Result{}, fmt.Errorf("unexpected isolated ready rows")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Body: "No exact ready unheld work is available."}}}, nil
		}
		return runtimeapi.Result{}, fmt.Errorf("unexpected job %s", r.Kind)
	})
	origin := sendProjectPlanRequest(t, c.f.s, "Review the independently authorized work.")
	for _, kind := range []string{"operator_message", "assignment"} {
		j, e := c.f.s.claim(nil)
		if e != nil || j == nil || j.Kind != kind {
			t.Fatalf("claim %s: %v", kind, e)
		}
		if e = c.f.s.runJob(context.Background(), runner, *j); e != nil {
			t.Fatal(e)
		}
	}
	var work, progress int
	if err := c.f.s.db.QueryRow(`SELECT (SELECT count(*) FROM task_origins o JOIN po_work_items i ON i.parent_task_id=o.task_id JOIN jobs j ON j.task_id=i.child_task_id AND j.kind='work' WHERE o.message_id=?),(SELECT count(*) FROM task_origins o JOIN messages m ON m.task_id=o.task_id JOIN po_explicit_progress p ON p.message_id=m.id WHERE o.message_id=?)`, origin, origin).Scan(&work, &progress); err != nil || work != 0 || progress != 1 {
		t.Fatalf("work=%d progress=%d: %v", work, progress, err)
	}
	c.fenceIntact(t)
}
