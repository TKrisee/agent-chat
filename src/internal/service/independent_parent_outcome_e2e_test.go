package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestAssessmentOutcomeStartsIndependentTrackedWork(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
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
			if _, e = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status) VALUES(?,?,?,?,?,'applied')`, assignment, idx, a.PlanKey, idx, hash); e != nil {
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
	started := make(chan string, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.IndependentParentOutcome {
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
			started <- req.ID
			return runtimeapi.Result{Text: "Fixture result"}, nil
		}
		return runtimeapi.Result{Text: "Fixture complete"}, nil
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	select {
	case <-started:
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
	var oldState, path, holdState, wakeState string
	if err = f.s.db.QueryRow(`SELECT j.status,p.path,h.status,w.status FROM jobs j JOIN persistent_workspace_jobs p ON p.job_id=j.id JOIN task_holds h ON h.job_id=? JOIN jobs w ON w.id=? WHERE j.id=?`, holdJob, parentWake, oldJob).Scan(&oldState, &path, &holdState, &wakeState); err != nil {
		t.Fatal(err)
	}
	if oldState != "uncertain" || path != oldPath || holdState != "active" || wakeState != "pending" {
		t.Fatalf("fence changed: %s %s %s", oldState, holdState, wakeState)
	}
}
