package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestAssessmentOutcomeStartsIndependentTrackedWork(t *testing.T) {
	runAssessmentOutcome(t, false, "")
}

func TestIndependentOutcomeStaleChildNotifiesWithoutStarting(t *testing.T) {
	runAssessmentOutcome(t, true, "")
}

func TestIndependentOutcomeCleanPreparationFailure(t *testing.T) {
	for _, state := range []string{"first-attempt", "previous-attempt"} {
		t.Run(state, func(t *testing.T) { runAssessmentOutcome(t, false, state) })
	}
}

func TestIndependentOutcomeCleanStartGateFailure(t *testing.T) {
	for _, state := range []string{"gate-first-attempt", "gate-previous-attempt", "gate-after-callback"} {
		t.Run(state, func(t *testing.T) { runAssessmentOutcome(t, false, state) })
	}
}

func TestIndependentOutcomeStaleGateRetainsAttemptedEvents(t *testing.T) {
	runAssessmentOutcome(t, false, "stale-at-gate")
}

func TestIndependentOutcomeSavedWorkerAlias(t *testing.T) {
	for _, scenario := range []string{"saved-alias", "saved-alias-ambiguous-at-dispatch", "saved-alias-stale-start"} {
		t.Run(scenario, func(t *testing.T) { runAssessmentOutcome(t, false, scenario) })
	}
}

func runAssessmentOutcome(t *testing.T, stale bool, storageFailure string) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
	savedAlias := strings.HasPrefix(storageFailure, "saved-alias")
	worker, oldChild, heldChild, oldJob, parentWake, holdJob := newID(), newID(), newID(), newID(), newID(), newID()
	wrongWorker := newID()
	var oldPath string
	err := f.s.write(func(tx *sql.Tx) error {
		var assignment string
		if e := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, f.task, f.po).Scan(&assignment); e != nil {
			return e
		}
		req := runtimeapi.Request{ID: assignment, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", InitialProjectPlan: true}
		encoded, e := json.Marshal(req)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, encoded, assignment); e != nil {
			return e
		}
		rootJob := newID()
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, 'active',?)`, f.task, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, worker, "Outcome worker"); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, wrongWorker, "Other worker"); e != nil {
			return e
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		for _, child := range []string{oldChild, heldChild} {
			if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha',?,'blocked',?)`, child, "Fixture child", f.po); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, child); e != nil {
				return e
			}
		}
		oldInput, oldReceipt := newID(), newID()
		if e = addMessage(tx, oldInput, f.po, worker, "po", "Old assigned scope", "alpha", oldChild); e != nil {
			return e
		}
		if e = addMessage(tx, oldReceipt, worker, f.po, "worker", "Old receipt", "alpha", oldChild); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", oldChild, oldReceipt, "review", "Review old receipt."); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, oldReceipt).Scan(&oldJob); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture uncertainty' WHERE id=?`, oldJob); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT path FROM persistent_workspace_jobs WHERE job_id=?`, oldJob).Scan(&oldPath); e != nil {
			return e
		}
		source := newID()
		if e = addMessage(tx, source, "service", f.po, "system", "Old outcome", "alpha", f.task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, assignment, f.priorAssignment); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", f.task, source, "po_followup", "Original parent followup."); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, source).Scan(&parentWake); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) VALUES(?,?,?,?)`, oldJob, f.task, oldChild, source); e != nil {
			return e
		}
		holdSource, supervisor, investSource, assessment := newID(), newID(), newID(), newID()
		if e = addMessage(tx, holdSource, f.po, root, "po", "Hold fixture", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','completed',?,0)`, holdJob, f.po, heldChild, holdSource, []byte("{}")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, holdJob, heldChild, f.po, f.priorAssignment, holdSource); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_local_holds(job_id) VALUES(?)`, holdJob); e != nil {
			return e
		}
		if e = addMessage(tx, supervisor, root, f.po, "root", "Assess hold", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_local_supervisions(hold_job_id,source_id) VALUES(?,?)`, holdJob, supervisor); e != nil {
			return e
		}
		if e = addMessage(tx, investSource, root, f.po, "root", "Inspect exact evidence", "alpha", heldChild); e != nil {
			return e
		}
		if e = addMessage(tx, assessment, f.po, f.po, "po", "A separate prerequisite needs evidence.", "alpha", heldChild); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO local_hold_investigations(source_id,hold_job_id,supervisor_source_id,assessment_id) VALUES(?,?,?,?)`, investSource, holdJob, supervisor, assessment); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_hold_investigation','completed',?,0)`, newID(), f.po, heldChild, investSource, []byte("{}")); e != nil {
			return e
		}
		actions := []runtimeapi.Action{{Type: "queue_work_item", Title: "Old", PlanKey: "old", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "old", ExternalIssueRole: "implementation"}, {Type: "queue_work_item", Title: "New", PlanKey: "new", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "implementation"}}
		for i := range actions {
			actions[i].Recipient = worker
		}
		if savedAlias {
			actions[1].Recipient = "Outcome worker"
			actions[1].DependsOn = []string{"old"}
		}
		payload, e := json.Marshal(runtimeapi.Result{Actions: actions})
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET result=? WHERE id=?`, payload, assignment); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_assignment_plans VALUES(?,?,'alpha')`, assignment, f.task); e != nil {
			return e
		}
		for idx, a := range actions {
			hash, e := planActionFingerprint(a)
			if e != nil {
				return e
			}
			status, child := "applied", ""
			if savedAlias && idx == 0 {
				child = oldChild
			}
			if savedAlias && idx == 1 {
				status = "pending"
			}
			if _, e = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,child_task_id) VALUES(?,?,?,?,?,?,?)`, assignment, idx, a.PlanKey, idx, hash, status, nullIfEmpty(child)); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO project_tracked_issues VALUES('alpha',?,?)`, a.ExternalIssueSource, a.ExternalIssueID); e != nil {
				return e
			}
		}
		_, e = tx.Exec(`INSERT INTO project_tracked_issue_work VALUES('alpha','tracker:fixture','old','implementation',?)`, oldChild)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	candidate, err := f.s.claim(nil)
	if err != nil || candidate == nil || !candidate.Request.IndependentParentOutcome {
		t.Fatalf("expected exact independent outcome candidate, error=%v", err)
	}
	if _, _, err = f.s.prepareCleanWorkspace(*candidate); err != nil {
		t.Fatal(err)
	}
	if savedAlias {
		var pinned, waiting int
		if err = f.s.db.QueryRow(`SELECT
			(SELECT count(*) FROM po_independent_outcome_issues WHERE source_id=? AND tracker='tracker:fixture' AND issue_id='new' AND worker_id=?),
			(SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='new' AND status='pending' AND reason='Required work is blocked: old')`, candidate.Source, worker).Scan(&pinned, &waiting); err != nil || pinned != 1 || waiting != 1 {
			t.Fatalf("saved alias didn't pin only the exact worker while retaining its dependency: pinned=%d waiting=%d error=%v", pinned, waiting, err)
		}
		if storageFailure == "saved-alias-stale-start" {
			testSavedAliasSuccessorWithheld(t, f.s, *candidate, worker, wrongWorker)
			return
		}
		if storageFailure == "saved-alias-ambiguous-at-dispatch" {
			testSavedAliasAmbiguousAtDispatch(t, f.s, *candidate, worker, wrongWorker)
			return
		}
	}
	if storageFailure == "stale-at-gate" {
		testIndependentOutcomeStaleGate(t, f.s, *candidate)
		return
	}
	if storageFailure != "" && !savedAlias {
		testIndependentOutcomeStorageFailure(t, f.s, *candidate, oldJob, storageFailure)
		return
	}
	if _, err = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
		t.Fatal(err)
	}
	staleStarted := false
	err = f.s.startGate(context.Background(), *candidate, func() error { staleStarted = true; return nil })
	if !errors.Is(err, runtimeapi.ErrStartWithheld) || staleStarted {
		t.Fatalf("stale goal allowed execution: started=%v error=%v", staleStarted, err)
	}
	if _, err = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, f.revision); err != nil {
		t.Fatal(err)
	}
	if err := f.s.disposition(candidate.ID, "pending", "execution withheld before launch", 0); err != nil {
		t.Fatal(err)
	}
	if stale {
		j, e := f.s.claim(nil)
		if e != nil || j == nil || !j.Request.IndependentParentOutcome {
			t.Fatalf("claim parent: %v", e)
		}
		a := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Scoped prerequisite", Body: "Produce scoped evidence.", Recipient: worker, ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "evidence"}
		if e = f.s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{a}}, nil, nil, nil); e != nil {
			t.Fatal(e)
		}
		if _, e = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); e != nil {
			t.Fatal(e)
		}
		if _, e = f.s.claim(nil); e != nil {
			t.Fatal(e)
		}
		var notices, blocked, starts int
		if e = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM workflow_notices WHERE event_key LIKE 'independent-stale:%'), (SELECT count(*) FROM po_independent_outcome_children c JOIN jobs j ON j.id=c.job_id JOIN tasks t ON t.id=j.task_id WHERE j.status='completed' AND t.status='blocked' AND j.diagnostic='Independent child work authority changed; no execution started.'), (SELECT count(*) FROM po_independent_outcome_children c JOIN workflow_notices n ON n.event_key='start:'||c.job_id)`).Scan(&notices, &blocked, &starts); e != nil || notices != 1 || blocked != 1 || starts != 0 {
			t.Fatalf("notices=%d blocked=%d starts=%d: %v", notices, blocked, starts, e)
		}
		return
	}
	started := make(chan runtimeapi.Request, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.IndependentParentOutcome {
			if req.DeltaPlanning || len(req.CurrentPlanRows) != 0 || req.CurrentPlanTruncated {
				return runtimeapi.Result{}, fmt.Errorf("independent wake retained delta planning")
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			proposal := func(id, role string) runtimeapi.Action {
				return runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Scoped prerequisite", Body: "Produce scoped evidence.", Recipient: worker, ExternalIssueSource: "tracker:fixture", ExternalIssueID: id, ExternalIssueRole: role}
			}
			wrong := proposal("new", "other")
			wrong.Recipient = wrongWorker
			return runtimeapi.Result{Actions: []runtimeapi.Action{proposal("old", "followup"), proposal("foreign", "implementation"), wrong, proposal("new", "evidence"), {Type: "report_progress", Project: "alpha", Body: "Continue independent evidence."}}}, nil
		}
		if req.Kind == "work" {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			started <- req
			return runtimeapi.Result{Text: "Fixture result"}, nil
		}
		return runtimeapi.Result{Text: "Fixture complete"}, nil
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	var startedRequest runtimeapi.Request
	select {
	case startedRequest = <-started:
	case <-time.After(12 * time.Second):
		rows, _ := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var kind, status, diagnostic string
				if rows.Scan(&kind, &status, &diagnostic) == nil {
					t.Log(kind, status, diagnostic)
				}
			}
		}
		var events, wakes int
		_ = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_parent_outcome_events),(SELECT count(*) FROM po_independent_outcome_wakes)`).Scan(&events, &wakes)
		t.Logf("events=%d wakes=%d", events, wakes)
		t.Fatal("independent worker did not start")
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_independent_outcome_proposals WHERE status='queued'`)
	waitProjectPlanCount(t, f.s, 3, `SELECT count(*) FROM po_independent_outcome_proposals WHERE status='rejected'`)
	if startedRequest.AgentID != worker {
		t.Fatalf("started worker=%s, want %s", startedRequest.AgentID, worker)
	}
	var tracker, issue, role string
	if err = f.s.db.QueryRow(`SELECT tracker,issue_id,work_role FROM po_independent_outcome_children WHERE job_id=?`, startedRequest.ID).Scan(&tracker, &issue, &role); err != nil || tracker != "tracker:fixture" || issue != "new" || role != "evidence" {
		t.Fatalf("started binding=%s/%s/%s: %v", tracker, issue, role, err)
	}
	for index, want := range []string{"rejected", "rejected", "rejected", "queued"} {
		var got string
		if err = f.s.db.QueryRow(`SELECT status FROM po_independent_outcome_proposals WHERE source_index=?`, index).Scan(&got); err != nil || got != want {
			t.Fatalf("proposal %d=%s want %s: %v", index, got, want, err)
		}
	}
	var oldState, path, holdState, wakeState string
	if err = f.s.db.QueryRow(`SELECT j.status,p.path,h.status,w.status FROM jobs j JOIN persistent_workspace_jobs p ON p.job_id=j.id JOIN task_holds h ON h.job_id=? JOIN jobs w ON w.id=? WHERE j.id=?`, holdJob, parentWake, oldJob).Scan(&oldState, &path, &holdState, &wakeState); err != nil {
		t.Fatal(err)
	}
	if oldState != "uncertain" || path != oldPath || holdState != "active" || wakeState != "pending" {
		t.Fatalf("fence changed: %s %s %s", oldState, holdState, wakeState)
	}
}

func testSavedAliasAmbiguousAtDispatch(t *testing.T, s *Service, outcome job, worker, other string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE agents SET name='Outcome worker' WHERE id=?`, other); err != nil {
		t.Fatal(err)
	}
	action := runtimeapi.Action{Type: "queue_work_item", Project: outcome.Project, Title: "Scoped prerequisite", Body: "Produce scoped evidence.", Recipient: worker,
		ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "evidence"}
	if err := s.complete(outcome, runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var rejected, jobs int
	err := s.db.QueryRow(`SELECT (SELECT count(*) FROM po_independent_outcome_proposals WHERE job_id=? AND status='rejected'),
		(SELECT count(*) FROM po_independent_outcome_children WHERE source_id=?)`, outcome.ID, outcome.Source).Scan(&rejected, &jobs)
	if err != nil || rejected != 1 || jobs != 0 {
		t.Fatalf("ambiguous worker name inherited work: rejected=%d child jobs=%d error=%v", rejected, jobs, err)
	}
}

func testSavedAliasSuccessorWithheld(t *testing.T, s *Service, outcome job, worker, successor string) {
	t.Helper()
	action := runtimeapi.Action{Type: "queue_work_item", Project: outcome.Project, Title: "Scoped prerequisite", Body: "Produce scoped evidence.", Recipient: worker,
		ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "evidence"}
	if err := s.complete(outcome, runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	leaf, err := s.claim(nil)
	if err != nil || leaf == nil || leaf.Kind != "work" || leaf.Agent != worker {
		t.Fatalf("expected scoped child bound to original worker: %v", err)
	}
	var event string
	if err := s.write(func(tx *sql.Tx) error {
		// A fabricated successor must not inherit the already pinned ID, even
		// if it is the sole current name match when the worker would start.
		if _, err := tx.Exec(`UPDATE agents SET name=CASE WHEN id=? THEN 'Old worker' ELSE 'Outcome worker' END WHERE id IN (?,?)`, worker, worker, successor); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT source_id FROM po_independent_outcome_children WHERE job_id=?`, leaf.ID).Scan(&event)
	}); err != nil {
		t.Fatal(err)
	}
	launched := false
	err = s.startGate(context.Background(), *leaf, func() error { launched = true; return nil })
	if !errors.Is(err, runtimeapi.ErrStartWithheld) || launched || event != outcome.Source {
		t.Fatalf("replacement worker inherited pinned authority: launched=%v error=%v", launched, err)
	}
}

func testIndependentOutcomeStorageFailure(t *testing.T, s *Service, candidate job, old, failure string) {
	t.Helper()
	atGate := strings.HasPrefix(failure, "gate-")
	previousAttempt := strings.HasSuffix(failure, "previous-attempt")
	afterCallback := failure == "gate-after-callback"
	if previousAttempt {
		runner := fastHandoffTestRunner(func(context.Context, runtimeapi.Request) (runtimeapi.Result, error) {
			return runtimeapi.Result{}, runtimeapi.ErrStartWithheld
		})
		if err := s.runJob(context.Background(), runner, candidate); err != nil {
			t.Fatal(err)
		}
		again, err := s.claim(nil)
		if err != nil || again == nil || again.ID != candidate.ID {
			t.Fatalf("previously attempted outcome was not retried: %v", err)
		}
		candidate = *again
	}
	breakCustody := func() error {
		if err := os.Remove(candidate.Request.Workspace); err != nil {
			return err
		}
		return os.WriteFile(candidate.Request.Workspace, []byte("Unexpected replacement"), 0600)
	}
	if !atGate {
		if err := breakCustody(); err != nil {
			t.Fatal(err)
		}
	}
	invoked, launches := false, 0
	runner := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
		invoked = true
		start := func() error { launches++; return nil }
		if afterCallback {
			if err := runtimeapi.StartThroughGate(ctx, start); err != nil {
				return runtimeapi.Result{}, err
			}
		}
		if err := breakCustody(); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{}, runtimeapi.StartThroughGate(ctx, start)
	})
	if err := s.runJob(context.Background(), runner, candidate); err != nil || invoked != atGate {
		t.Fatalf("storage failure runner invoked=%v launches=%d error=%v", invoked, launches, err)
	}
	if afterCallback {
		var status string
		var held, noStart int
		err := s.db.QueryRow(`SELECT status,
			(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=jobs.source_id),
			(SELECT count(*) FROM workflow_notices WHERE event_key=?) FROM jobs WHERE id=?`, "independent-outcome-storage:"+candidate.ID, candidate.ID).Scan(&status, &held, &noStart)
		if err != nil || launches != 1 || status != "submitted" || held != 1 || noStart != 0 {
			t.Fatalf("previously entered callback incorrectly settled: launches=%d status=%s held=%d notices=%d error=%v", launches, status, held, noStart, err)
		}
		return
	}
	if launches != 0 {
		t.Fatalf("storage failure entered the launch callback %d times", launches)
	}
	var status, diagnostic, oldStatus string
	var blocked, notice, reserved, released, storageFences, oldDelivery int
	err := s.db.QueryRow(`SELECT j.status,j.diagnostic,c.blocked,old.status,
		(SELECT count(*) FROM workflow_notices WHERE event_key=?),
		(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=j.source_id),
		(SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=j.task_id AND delivered_source_id IS NULL),
		(SELECT count(*) FROM po_independent_outcome_storage_failures WHERE wake_source_id=j.source_id),
		(SELECT count(*) FROM po_parent_outcome_events WHERE job_id=old.id AND delivered_source_id IS NOT NULL AND delivered_source_id<>j.source_id)
		FROM jobs j JOIN clean_workspace_jobs c ON c.job_id=j.id JOIN jobs old ON old.id=? WHERE j.id=?`, "independent-outcome-storage:"+candidate.ID, old, candidate.ID).
		Scan(&status, &diagnostic, &blocked, &oldStatus, &notice, &reserved, &released, &storageFences, &oldDelivery)
	if err != nil {
		t.Fatal(err)
	}
	wantReserved, wantReleased := 0, 1
	if previousAttempt {
		wantReserved, wantReleased = 1, 0
	}
	stage := "preparation"
	if atGate {
		stage = "verification at the start gate"
	}
	if status != "completed" || !strings.Contains(diagnostic, stage) || blocked != 1 || notice != 1 || reserved != wantReserved || released != wantReleased || storageFences != wantReleased || oldStatus != "uncertain" || oldDelivery != 1 {
		t.Fatalf("status=%s diagnostic=%q blocked=%d notice=%d reserved=%d released=%d storage fences=%d old status=%s old delivery=%d", status, diagnostic, blocked, notice, reserved, released, storageFences, oldStatus, oldDelivery)
	}
	for range 2 {
		if err := s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	var wakes int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_independent_outcome_wakes WHERE parent_task_id=?`, candidate.Task).Scan(&wakes); err != nil || wakes != 1 {
		t.Fatalf("reconciliation recreated a failed storage wake: count=%d error=%v", wakes, err)
	}
}

func testIndependentOutcomeStaleGate(t *testing.T, s *Service, candidate job) {
	t.Helper()
	launched := false
	runner := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
		if _, err := s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id=?`, newID(), candidate.Project); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{}, runtimeapi.StartThroughGate(ctx, func() error { launched = true; return nil })
	})
	if err := s.runJob(context.Background(), runner, candidate); err != nil || launched {
		t.Fatalf("stale gate launched=%v error=%v", launched, err)
	}
	if claim, err := s.claim(nil); err != nil || claim != nil {
		t.Fatalf("stale wake became executable after refusal: claim=%+v error=%v", claim, err)
	}
	var status string
	var retained, notice int
	err := s.db.QueryRow(`SELECT status,
		(SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=jobs.source_id),
		(SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key=? AND instr(m.text,'1 delivered child events remain reserved')>0)
		FROM jobs WHERE id=?`, "independent-outcome-stale:"+candidate.ID, candidate.ID).Scan(&status, &retained, &notice)
	if err != nil || status != "completed" || retained != 1 || notice != 1 {
		t.Fatalf("stale wake settlement: status=%s retained=%d notices=%d error=%v", status, retained, notice, err)
	}
}
