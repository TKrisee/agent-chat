package service

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogFollowupRecoveryOnStartup(t *testing.T) {
	for _, outcome := range []string{"worker veto", "planning wake veto", "wrong project", "revoked grant", "transfer timeout", "legacy decline", "legacy completed"} {
		t.Run(outcome, func(t *testing.T) {
			testBacklogFollowupRecoveryOnStartup(t, outcome)
		})
	}
}

func testBacklogFollowupRecoveryOnStartup(t *testing.T, outcome string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := newID()
	form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-9001", "INL-9002", "INL-9003"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": "Fixture", "status": "Backlog", "state_type": "unstarted", "description": "Scoped"} {
			form.Add(k, v)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body.String())
	}

	var parent, first, second, sibling string
	failed, failedSource, accepted, receipt := newID(), newID(), newID(), newID()
	const evidence = "Accepted register remains incomplete by scope."
	if err := f.s.write(func(tx *sql.Tx) error {
		var assignment, plan string
		if err := tx.QueryRow(`SELECT b.parent_id,b.assignment_id,j.id FROM backlog_snapshots b JOIN backlog_plan_turns turn ON turn.snapshot_id=b.id JOIN jobs j ON j.source_id=turn.source_id WHERE b.id=?`, snapshot).Scan(&parent, &assignment, &plan); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',result='{}' WHERE id=?`, plan); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE backlog_snapshot_issues SET disposition='ready',worker_id=?,work_title=issue_id,brief='Authorized fixture scope.' WHERE snapshot_id=?`, f.worker, snapshot); err != nil {
			return err
		}
		if err := f.s.admitBacklogReady(tx, snapshot); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT i.child_id FROM backlog_snapshot_issues i WHERE i.snapshot_id=? AND i.issue_id='INL-9001'`, snapshot).Scan(&first); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT i.child_id,j.id FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id WHERE i.snapshot_id=? AND i.issue_id='INL-9002'`, snapshot).Scan(&second, &sibling); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed' WHERE task_id=? AND kind='work'`, first); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='completed',owner_id=? WHERE id=?`, f.po, first); err != nil {
			return err
		}
		if err := addMessage(tx, receipt, f.worker, f.po, "worker", evidence, "alpha", first); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'review','completed','{}','{}',0)`, accepted, f.po, first, receipt); err != nil {
			return err
		}
		report := newID()
		if err := addMessage(tx, report, f.po, f.po, "po", evidence, "alpha", first); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO accepted_task_reports(task_id,message_id,job_id) VALUES(?,?,?)`, first, report, accepted); err != nil {
			return err
		}
		if err := addMessage(tx, failedSource, "service", f.po, "system", "Work item outcomes:", "alpha", parent); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) VALUES(?,?,?,?)`, accepted, parent, first, failedSource); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, failedSource, plan, assignment); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,diagnostic,next_at)
		  VALUES(?,?,'alpha',?,?,'po_followup','completed','{}','{"text":"Unapplied."}',?,0)`, failed, f.po, parent, failedSource, rejectedBacklogFollowup); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO job_timing(job_id,enqueued_at,settled_at) VALUES(?,1,4)`, failed); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome) VALUES(?,1,1,2,3,4,'completed')`, failed); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id IN (?,?)`, parent, second); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=?`, backlogChildNeverLaunched, sibling); err != nil {
			return err
		}
		return workflowNotice(tx, "alpha", "blocked:"+failed, "A task could not continue.")
	}); err != nil {
		t.Fatal(err)
	}

	// An unrelated approval still wins over an otherwise exact recovery.
	approval := newID()
	if _, err := f.s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Review first.','pending')`, approval, parent, f.po); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='blocked'`, parent)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_followup_recoveries`)
	if _, err := f.s.db.Exec(`UPDATE approvals SET status='denied' WHERE id=?`, approval); err != nil {
		t.Fatal(err)
	}
	var exactAssignment string
	if err := f.s.db.QueryRow(`SELECT assignment_id FROM po_followups WHERE source_id=?`, failedSource).Scan(&exactAssignment); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`UPDATE po_followups SET assignment_id=? WHERE source_id=?`, receipt, failedSource); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='blocked'`, parent)
	if _, err := f.s.db.Exec(`UPDATE po_followups SET assignment_id=? WHERE source_id=?`, exactAssignment, failedSource); err != nil {
		t.Fatal(err)
	}
	// Startup must recover without another message or a new plan run.
	for i := 0; i < 2; i++ {
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='completed'`, first)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND result='{"text":"Unapplied."}' AND diagnostic=? AND status='completed'`, failed, rejectedBacklogFollowup)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND task_id=? AND status='pending'`, sibling, second)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_no_launch_rearms WHERE job_id=? AND failed_job_id=? AND diagnostic=?`, sibling, failed, backlogChildNeverLaunched)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'`, second)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE source_id=? AND kind='review' AND status='completed'`, receipt)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_followup_recovery_assessments r
		JOIN jobs j ON j.source_id=r.source_id
		JOIN po_followups follow ON follow.source_id=r.source_id
		JOIN messages m ON m.id=j.source_id
		WHERE r.failed_job_id=? AND j.task_id=? AND j.kind='po_followup' AND j.status='pending'
		AND follow.ordinal=2 AND follow.assignment_id=? AND m.sender='service' AND instr(m.text,?)>0 AND instr(m.text,'Unapplied.')=0`,
		failed, parent, exactAssignment, evidence)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND delivered_source_id=?`, accepted, failedSource)

	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_plan_turns WHERE snapshot_id=?`, snapshot)

	// A real planning action is rolled back when the selected worker became
	// uncertain after the follow-up was offered. The saved plan stays active.
	var assessment job
	uncertain, uncertainTask := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=(SELECT source_id FROM backlog_followup_recovery_assessments WHERE failed_job_id=?)`, failed))
		if err != nil {
			return err
		}
		if err := raw.decodeRequest(); err != nil {
			return err
		}
		assessment = raw.job
		if _, err := tx.Exec(`UPDATE jobs SET status='running' WHERE id=?`, assessment.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'alpha','Uncertain independent work','blocked',?)`, uncertainTask, f.worker); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'work','uncertain','{}',0)`, uncertain, f.worker, uncertainTask, receipt); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO job_timing(job_id,enqueued_at,settled_at) VALUES(?,1,4)`, uncertain)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	proposal := runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "report_progress", Recipient: "root", Body: "This progress must not commit with rejected work."},
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Unapplied new work", Body: "Independent fixture work."},
	}}
	expected := "%uncertain%"
	switch outcome {
	case "planning wake veto":
		if _, err := f.s.db.Exec(`INSERT INTO po_planning_wakes(source_id) VALUES(?)`, assessment.Source); err != nil {
			t.Fatal(err)
		}
	case "wrong project":
		proposal.Actions[1].Project = "other"
		expected = "%outside role or task scope%"
	case "revoked grant":
		destination := newID()
		if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,'Alternate','worker','alpha','model','medium')`, destination); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
			t.Fatal(err)
		}
		proposal.Actions[1].Recipient = destination
		expected = "%saved backlog follow-up authority changed%"
	}
	if err := f.s.complete(assessment, proposal, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic LIKE ?`, assessment.ID, expected)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM tasks WHERE title='Unapplied new work'`)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM messages WHERE text='This progress must not commit with rejected work.'`)
	if outcome == "revoked grant" {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='blocked'`, parent)
		waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "backlog-followup-ended:"+assessment.ID)
		return
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM workflow_notices WHERE event_key=?`, "backlog-followup-ended:"+assessment.ID)
	if outcome == "planning wake veto" {
		if err := f.s.complete(assessment, proposal, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic LIKE '%uncertain%'`, assessment.ID)
		waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM jobs WHERE task_id=? AND status='pending'`, parent)
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'`, uncertain)
	}
	if outcome == "wrong project" || outcome == "planning wake veto" {
		return
	}

	// Reproduce the old durable shape on the same ledger-bound assessment.
	// An unrelated block marker must never be treated as this historical defect.
	legacyDiagnostic := legacyUncertainWorkerPlanningPrefix + f.worker + legacyUncertainWorkerPlanningSuffix
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, parent); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET diagnostic=? WHERE id=?`, legacyDiagnostic, assessment.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE job_timing SET settled_at=8 WHERE job_id=?`, assessment.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome) VALUES(?,1,5,6,7,8,'completed')`, assessment.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='blocked'`, parent)
	var laterChild, laterJob string
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT t.id,j.id FROM backlog_snapshot_issues i JOIN tasks t ON t.id=i.child_id
			JOIN jobs j ON j.task_id=t.id AND j.kind='work' WHERE i.snapshot_id=? AND i.issue_id='INL-9003'`, snapshot).Scan(&laterChild, &laterJob); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, laterChild); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic=? WHERE id=?`, backlogChildNeverLaunched, laterJob); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE job_timing SET settled_at=9 WHERE job_id=?`, laterJob); err != nil {
			return err
		}
		return workflowNotice(tx, "alpha", "blocked:"+assessment.ID, "The old snapshot follow-up exhausted its allowance.")
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_followup_recoveries WHERE failed_job_id=? AND snapshot_id=?`, assessment.ID, snapshot)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_followup_recovery_assessments`)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'`, uncertain)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND task_id=? AND status='pending'`, laterJob, laterChild)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_no_launch_rearms WHERE job_id=? AND failed_job_id=? AND settled_at=9`, laterJob, assessment.ID)
	if outcome == "legacy decline" || outcome == "legacy completed" {
		testLegacyBacklogTransferAvailability(t, f, snapshot, parent, second, outcome == "legacy completed")
		return
	}
	testBacklogTransferAvailability(t, f, snapshot, parent, uncertain, second)
}

func testBacklogTransferAvailability(t *testing.T, f fastHandoffE2E, snapshot, parent, fence, child string) {
	t.Helper()
	assertWaiting := func() {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
			WHERE n.event_key LIKE 'backlog-transfer-wait:'||?||':%' AND instr(m.text,?)>0 AND instr(m.text,?)>0 AND instr(m.text,?)>0`,
			snapshot, child, f.worker, fence)
	}
	assertWaiting()
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_transfer_turns WHERE snapshot_id=?`, snapshot)
	first, second := newID(), newID()
	addWorker := func(id, name string) {
		t.Helper()
		if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, id, name); err != nil {
			t.Fatal(err)
		}
	}
	addWorker(first, "First alternate")
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_transfer_turns WHERE snapshot_id=?`, snapshot)
	var occupied job
	if err := f.s.write(func(tx *sql.Tx) error {
		a, err := getAgent(tx, first)
		if err != nil {
			return err
		}
		source := newID()
		if err := addMessage(tx, source, operator, a.ID, "operator", "Independent fixture work is occupying this worker.", "alpha", ""); err != nil {
			return err
		}
		if err := f.s.enqueue(tx, a, "alpha", "", source, groupMessageKind, "Existing independent work."); err != nil {
			return err
		}
		raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=?`, source))
		if err != nil {
			return err
		}
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		occupied = raw.job
		_, err = tx.Exec(`UPDATE jobs SET status='running' WHERE id=?`, occupied.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	active := map[string]bool{first: true, f.worker: true}
	if claimed, err := f.s.claim(active); err != nil || claimed != nil {
		t.Fatalf("empty claim must not invoke PO: %v %v", claimed, err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_transfer_turns turn JOIN jobs j ON j.source_id=turn.source_id
		WHERE turn.snapshot_id=? AND j.status='completed' AND j.diagnostic LIKE '%at claim%'
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id)`, snapshot)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE snapshot_id=?`, snapshot)
	assertWaiting()

	// Completing normal independent work makes the worker available and runs
	// project reconciliation. No startup or operator message is necessary.
	if err := f.s.complete(occupied, runtimeapi.Result{Text: "Independent worker now finished."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	firstOffer, err := f.s.claim(active)
	if err != nil || firstOffer == nil || !strings.Contains(firstOffer.Request.Instructions, "First alternate") {
		t.Fatalf("ordinary worker completion did not yield a fresh offer: %v", err)
	}
	decline := runtimeapi.Result{Text: "The offered worker cannot perform the saved Unity task."}
	if err = f.s.complete(*firstOffer, decline, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_transfer_turns WHERE snapshot_id=?`, snapshot)
	addWorker(second, "New alternate")
	if err = f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	newOffer, err := f.s.claim(active)
	if err != nil || newOffer == nil || !strings.Contains(newOffer.Request.Instructions, "New alternate") {
		t.Fatalf("distinct destination did not yield an offer: %v", err)
	}
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE source_id=? AND destination_id=?`, newOffer.Source, first)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE source_id=? AND destination_id=?`, newOffer.Source, second)
	transfer := runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: runtimeapi.TransferSnapshotWorkAction, Project: "alpha", Task: child, Recipient: second,
	}}}
	if err = f.s.complete(*newOffer, transfer, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, newOffer.ID)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM snapshot_work_transfers WHERE child_id=? AND new_worker_id=?`, child, second)
	waitProjectPlanCount(t, f.s, 3, `SELECT count(*) FROM backlog_transfer_turns WHERE snapshot_id=?`, snapshot)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'`, fence)
}

func testLegacyBacklogTransferAvailability(t *testing.T, f fastHandoffE2E, snapshot, parent, child string, accepted bool) {
	t.Helper()
	old, next := newID(), newID()
	if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,'Original alternate','worker','alpha','model','medium')`, old); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var existing job
	if err := f.s.write(func(tx *sql.Tx) error {
		raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=(SELECT source_id FROM backlog_transfer_assessments WHERE snapshot_id=?)`, snapshot))
		if err != nil {
			return err
		}
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		raw.Request.ParentPlanning = true
		text, refreshed, err := refreshSnapshotWorkerOffer(tx, raw.job)
		if err != nil {
			return err
		}
		if !refreshed || !strings.Contains(text, "Eligible transfer destinations:") {
			t.Fatal("expected actual legacy offer format")
		}
		raw.Request.Instructions = text
		existing = raw.job
		body, err := json.Marshal(raw.Request)
		if err != nil {
			return err
		}
		if accepted {
			po, err := getAgent(tx, f.po)
			if err != nil {
				return err
			}
			if err := f.s.transferSnapshotWork(tx, raw.job, po, runtimeapi.Action{
				Type: runtimeapi.TransferSnapshotWorkAction, Project: "alpha", Task: child, Recipient: old,
			}); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(`DELETE FROM backlog_transfer_turns WHERE source_id=?`, raw.Source); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE jobs SET request=?,status='completed',result='{"text":"Original decision."}' WHERE id=?`, body, raw.ID); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome) VALUES(?,1,5,6,7,8,'completed')`, raw.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_transfer_turns WHERE snapshot_id=?`, snapshot)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE source_id=? AND destination_id=?`, existing.Source, old)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND result='{"text":"Original decision."}'`, existing.ID)
	if accepted {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM snapshot_work_transfers WHERE child_id=? AND new_worker_id=?`, child, old)
	}
	if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,'Additional alternate','worker','alpha','model','medium')`, next); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	active := map[string]bool{f.worker: true, old: true, next: true}
	fresh, err := f.s.claim(active)
	if err != nil || fresh == nil || !strings.Contains(fresh.Request.Instructions, "Additional alternate") {
		t.Fatalf("new capacity must still be claimable: %v", err)
	}
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE source_id=? AND destination_id=?`, fresh.Source, old)
	want := 2
	if accepted {
		want = 1
	}
	waitProjectPlanCount(t, f.s, want, `SELECT count(*) FROM backlog_transfer_offered_pairs WHERE source_id=? AND destination_id=?`, fresh.Source, next)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
}
