package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestExplicitLateSnapshotScopeDefersOldClaimAndOffer(t *testing.T) {
	for _, mode := range []string{"normal", "protected approval", "protected input", "approval before native start", "fulfilled by exact accepted receipts", "legacy accepted implementation"} {
		t.Run(mode, func(t *testing.T) { exerciseExplicitLateSnapshot(t, mode) })
	}
}

func exerciseExplicitLateSnapshot(t *testing.T, mode string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	grant := newID()
	if got := postBacklogIntake(f.s, grant, "/backlog alpha --snapshot\nThe PO may assign the approved work."); got != 201 {
		t.Fatalf("snapshot grant status %d", got)
	}
	snapshot := newID()
	legacy := mode == "legacy accepted implementation"
	fulfillment := mode == "fulfilled by exact accepted receipts" || legacy
	issues := []string{"INL-1234", "INL-1235"}
	if fulfillment {
		issues = append(issues, "INL-1236")
	}
	form := url.Values{"id": {snapshot}, "source_project": {"external-project"}, "pagination_complete": {"true"}}
	for _, issue := range issues {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue, "status": "Open", "state_type": "unstarted", "description": "Scoped."} {
			form.Add(k, v)
		}
	}
	r := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != 202 {
		t.Fatalf("snapshot status %d: %s", w.Code, w.Body.String())
	}
	attestation := url.Values{"id": {newID()}, "snapshot": {snapshot}, "grant": {grant}, "provider": {"tracker:fixture"},
		"namespace": {"tenant-1"}, "source_project": {"external-project"}, "external_project": {"stable-project-uid"}, "issue_id": {"INL-1234"}, "revision": {"r1"}, "issue_uid": {"issue-uid-1234"}}
	postIdentity := func() int {
		r := httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot/identity", strings.NewReader(attestation.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, r)
		return w.Code
	}
	if !legacy {
		attestation.Set("grant", newID())
		if got := postIdentity(); got != 409 {
			t.Fatalf("unbound original operator grant accepted: %d", got)
		}
		attestation.Set("grant", grant)
		attestation.Set("source_project", "different-external-project")
		if got := postIdentity(); got != 409 {
			t.Fatalf("foreign project attested: %d", got)
		}
		attestation.Set("source_project", "external-project")
		if got := postIdentity(); got != 202 {
			t.Fatalf("exact tracker attestation: %d", got)
		}
		if got := postIdentity(); got != 202 {
			t.Fatalf("exact tracker attestation replay: %d", got)
		}
		attestation.Set("external_project", "other-stable-project-uid")
		if got := postIdentity(); got != 409 {
			t.Fatalf("stable external project identity changed on replay: %d", got)
		}
		attestation.Set("external_project", "stable-project-uid")
	}
	namespace := "tenant-1"
	if legacy {
		namespace = ""
		attestation.Del("namespace")
	}
	binding := snapshotIdentityDigest("tracker:fixture", namespace, "stable-project-uid", "issue-uid-1234")
	criteria := snapshotIdentityDigest(binding, "r1", "Implement and validate.")
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	actions := []runtimeapi.Action{
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1234", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Apply and verify initial scope", Body: "Implement and validate."},
		{Type: "plan_backlog_issue", BacklogIssueID: "INL-1235", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Independent saved issue", Body: "Do the other authorized work."},
	}
	if fulfillment {
		actions = append(actions, runtimeapi.Action{Type: "plan_backlog_issue", BacklogIssueID: "INL-1236", BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.worker, Title: "Dependent issue", Body: "Begin only following fulfilled scope.", DependsOn: []string{"INL-1234"}})
	}
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: actions})
	var old, untouched, savedParent string
	if err := f.s.db.QueryRow(`SELECT b.parent_id,
		(SELECT j.id FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id WHERE i.snapshot_id=b.id AND i.issue_id='INL-1234'),
		(SELECT j.id FROM backlog_snapshot_issues i JOIN jobs j ON j.task_id=i.child_id WHERE i.snapshot_id=b.id AND i.issue_id='INL-1235')
		FROM backlog_snapshots b WHERE b.id=?`, snapshot).Scan(&savedParent, &old, &untouched); err != nil {
		t.Fatal(err)
	}
	var oldChild, source string
	if err := f.s.db.QueryRow("SELECT task_id,source_id FROM jobs WHERE id=?", old).Scan(&oldChild, &source); err != nil {
		t.Fatal(err)
	}
	addApproval := func() {
		t.Helper()
		if _, err := f.s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Protected choice','Operator approval required for the old scope.','pending')`, newID(), oldChild, f.po); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "protected approval" {
		addApproval()
	}
	if mode == "protected input" {
		if _, err := f.s.db.Exec("INSERT INTO attachments VALUES(?,?,?,?,?)", newID(), source, "approved-input.txt", "text/plain", []byte("Protected input.")); err != nil {
			t.Fatal(err)
		}
	}
	if got := postBacklogIntake(f.s, newID(), "Handle the explicitly reconciled later scope only."); got != 201 {
		t.Fatalf("ordinary Root ingress status %d", got)
	}
	active := map[string]bool{f.worker: true}
	claim := func(kind string) job {
		t.Helper()
		j, err := f.s.claim(active)
		if err != nil || j == nil || j.Kind != kind {
			t.Fatalf("claim %s: %v %v", kind, j, err)
		}
		return *j
	}
	rootJob := claim("operator_message")
	completeBacklogStep(t, f.s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Later scoped implementation", Body: "Coordinate the known overlap before dispatch."}}})
	po := claim("assignment")
	exact := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", PlanKey: "later", Recipient: "Specialist",
		Title: "Implement the newer exact scope", Body: "Implement the overlapping part.", ExternalIssueSource: "tracker:fixture",
		ExternalIssueID: "INL-1234", ExternalIssueRole: "implementation", SavedSnapshotID: snapshot, SavedSnapshotRevision: "r1", SavedSnapshotEvidence: "implementation", SavedSnapshotIdentity: binding}
	stale := exact
	stale.PlanKey, stale.ExternalIssueRole, stale.SavedSnapshotRevision = "stale", "old_scope", "different"
	if !legacy && (!strings.Contains(po.Request.Instructions, "saved_snapshot_identity="+binding) || !strings.Contains(po.Request.Instructions, "saved_snapshot_criteria="+criteria)) {
		t.Fatal("ordinary PO planning turn lacks trusted issue and criteria")
	}
	wrongProvider := exact
	wrongProvider.ExternalIssueSource, wrongProvider.PlanKey = "tracker:foreign", "foreign-provider"
	wrongProject := exact
	wrongProject.SavedSnapshotIdentity, wrongProject.ExternalIssueRole, wrongProject.PlanKey = snapshotIdentityDigest("tracker:fixture", "tenant-1", "different-project", "issue-uid-1234"), "wrong-project", "foreign-project"
	sameDisplayID := exact
	sameDisplayID.SavedSnapshotIdentity, sameDisplayID.ExternalIssueRole, sameDisplayID.PlanKey = snapshotIdentityDigest("tracker:fixture", "tenant-1", "stable-project-uid", "wrong-canonical-uid"), "wrong-uid", "foreign-display-id"
	actions = []runtimeapi.Action{{Type: "create_worker", Title: "Specialist"}, exact, stale, wrongProvider, wrongProject, sameDisplayID}
	if legacy {
		unbound := exact
		unbound.SavedSnapshotID, unbound.SavedSnapshotRevision, unbound.SavedSnapshotEvidence, unbound.SavedSnapshotIdentity = "", "", "", ""
		actions = []runtimeapi.Action{{Type: "create_worker", Title: "Specialist"}, unbound}
	}

	completeBacklogStep(t, f.s, po, runtimeapi.Result{Actions: actions})
	var links, staleAdmitted int
	if mode == "protected approval" || mode == "protected input" {
		var linked, successor int
		err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM snapshot_late_scope_links), (SELECT count(*) FROM project_tracked_issue_work WHERE project_id='alpha' AND issue_id='INL-1234')`).Scan(&linked, &successor)
		if err != nil || linked != 0 || successor != 0 {
			t.Fatalf("protected scope was bypassed: links=%d newer=%d err=%v", linked, successor, err)
		}
		return
	}
	err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM snapshot_late_scope_links WHERE original_job_id=? AND snapshot_id=? AND revision='r1' AND source='tracker:fixture'),
		(SELECT count(*) FROM project_tracked_issue_work WHERE project_id='alpha' AND (source='tracker:foreign' OR work_role IN ('old_scope','wrong-project','wrong-uid')))`, old, snapshot).Scan(&links, &staleAdmitted)
	if err != nil || (!legacy && links != 1) || (legacy && links != 0) || staleAdmitted != 0 {
		t.Fatalf("exact links=%d stale work=%d err=%v", links, staleAdmitted, err)
	}
	var specialist string
	if err = f.s.db.QueryRow("SELECT id FROM agents WHERE project_id='alpha' AND name='Specialist'").Scan(&specialist); err != nil {
		t.Fatal(err)
	}
	if !legacy {
		next, err := f.s.claim(map[string]bool{specialist: true})
		if err != nil || next == nil || next.ID != untouched {
			var first, other, parent string
			if e := f.s.db.QueryRow(`SELECT (SELECT status || ":" || IFNULL(diagnostic,"") FROM jobs WHERE id=?),(SELECT status || ":" || IFNULL(diagnostic,"") FROM jobs WHERE id=?),(SELECT status FROM tasks WHERE id=?)`, old, untouched, savedParent).Scan(&first, &other, &parent); e != nil {
				t.Fatal(e)
			}
			t.Logf("old=%s independent=%s parent=%s", first, other, parent)
			t.Fatalf("original worker claim should stay on its independent row, got %v %v", next, err)
		}
	}
	if fulfillment {
		var reportIDs []string
		for i := 0; i < 2; i++ {
			workerJob := claim("work")
			if workerJob.Agent != specialist {
				t.Fatalf("expected linked specialist work, got %s", workerJob.Agent)
			}
			completeBacklogStep(t, f.s, workerJob, runtimeapi.Result{Text: "Scoped work completed with evidence."})
			for {
				poJob, err := f.s.claim(map[string]bool{f.worker: true, specialist: true})
				if err != nil || poJob == nil {
					t.Fatalf("claim child review: %v %v", poJob, err)
				}
				if poJob.Kind == "po_followup" {
					completeBacklogStep(t, f.s, *poJob, runtimeapi.Result{Text: "Continue active review."})
					continue
				}
				if poJob.Kind != "review" || poJob.Task != workerJob.Task {
					t.Fatalf("expected review of %s, got %s %s", workerJob.Task, poJob.Kind, poJob.Task)
				}
				completeBacklogStep(t, f.s, *poJob, runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "accept_result", Recipient: specialist}, {Type: "report", Body: "Accepted exact linked work."},
				}})
				break
			}
			var report string
			if err := f.s.db.QueryRow("SELECT message_id FROM accepted_task_reports WHERE task_id=?", workerJob.Task).Scan(&report); err != nil {
				t.Fatal(err)
			}
			reportIDs = append(reportIDs, report)
			if i == 0 {
				planning := claim("po_followup")
				validation := exact
				validation.Title, validation.Body = "Validate the implemented scope", "Review behavior against the original acceptance."
				validation.PlanKey, validation.ExternalIssueRole, validation.SavedSnapshotEvidence = "validation", "validation", "validation"
				actions := []runtimeapi.Action{validation}
				if legacy {
					attestation.Set("implementation_child", workerJob.Task)
					attestation.Set("implementation_report", newID())
					if got := postIdentity(); got != 409 {
						t.Fatalf("unrelated legacy receipt attested: %d", got)
					}
					attestation.Set("implementation_report", report)
					if got := postIdentity(); got != 202 {
						t.Fatalf("legacy identity attestation: %d", got)
					}
					actions = []runtimeapi.Action{exact, validation}
				}
				completeBacklogStep(t, f.s, planning, runtimeapi.Result{Actions: actions})
			}
		}
		followup := claim("po_followup")
		action := runtimeapi.Action{Type: runtimeapi.FulfillSnapshotScopeAction, Project: "alpha", Task: oldChild,
			SavedSnapshotID: snapshot, SavedSnapshotRevision: "r1", SavedSnapshotIdentity: binding, SavedSnapshotCriteria: criteria, DependsOn: reportIDs, Body: "The implementation and validation reports establish both original criteria: implement and validate."}
		if err := f.s.write(func(tx *sql.Tx) error {
			unattested := action
			unattested.SavedSnapshotCriteria = ""
			if err := f.s.fulfillSnapshotScope(tx, followup, unattested); !errors.Is(err, errWorkflow) {
				t.Fatalf("missing original coverage was accepted: %v", err)
			}
			forged := followup
			forged.Agent = specialist
			forged.Request.Role = "worker"
			if err := f.s.fulfillSnapshotScope(tx, forged, action); !errors.Is(err, errWorkflow) {
				t.Fatalf("non-PO was accepted: %v", err)
			}
			wrong := action
			wrong.DependsOn = []string{reportIDs[0], newID()}
			if err := f.s.fulfillSnapshotScope(tx, followup, wrong); !errors.Is(err, errWorkflow) || !strings.Contains(err.Error(), "need exact PO-accepted implementation and validation") {
				t.Fatalf("wrong validation did not reject for the right reason: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		completeBacklogStep(t, f.s, followup, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
		var status, childStatus string
		var ledger, attempts, admitted, reports int
		err := f.s.db.QueryRow(`SELECT j.status,t.status,
			(SELECT count(*) FROM snapshot_late_scope_fulfillments WHERE original_job_id=j.id),
			(SELECT count(*) FROM job_attempt_timing WHERE job_id=j.id),
			(SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1236' AND child_id IS NOT NULL),
			(SELECT count(*) FROM accepted_task_reports WHERE task_id=t.id)
			FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.id=?`, snapshot, old).Scan(&status, &childStatus, &ledger, &attempts, &admitted, &reports)
		if err != nil || status != "completed" || childStatus != "completed" || ledger != 1 || attempts != 0 || admitted != 1 || reports != 0 {
			t.Fatalf("fulfillment: job=%s child=%s ledger=%d attempts=%d dependent=%d invented reports=%d error=%v", status, childStatus, ledger, attempts, admitted, reports, err)
		}
		items, err := backlogSnapshotItems(f.s.db, snapshot, 512)
		if err != nil || items[0].Fulfillment == nil || items[0].Fulfillment.Decision != "po_attested_fulfillment" || items[0].Fulfillment.ValidationReport != reportIDs[1] {
			t.Fatalf("public snapshot missing PO acceptance evidence: %+v, %v", items, err)
		}
		state, err := f.s.state()
		if err != nil {
			t.Fatal(err)
		}
		var fulfillment *savedScopeReportReferences
		for _, activity := range state.Jobs {
			if activity.ID == old {
				fulfillment = activity.SavedScopeFulfillment
			}
		}
		if fulfillment == nil || fulfillment.Implementation != reportIDs[0] || fulfillment.Validation != reportIDs[1] {
			t.Fatalf("project activity missing original job's accepted reports: %+v", fulfillment)
		}
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.fulfillSnapshotScope(tx, followup, action) }); err != nil {
			t.Fatalf("exact replay: %v", err)
		}
		return
	}
	if mode == "approval before native start" {
		newer := claim("work")
		if newer.Agent != specialist {
			t.Fatalf("expected linked successor, got %s", newer.Agent)
		}
		addApproval()
		started := false
		err := f.s.startGate(context.Background(), newer, func() error { started = true; return nil })
		if !errors.Is(err, runtimeapi.ErrStartWithheld) || started {
			t.Fatalf("late approval did not prevent launch: started=%v err=%v", started, err)
		}
		if err = f.s.disposition(newer.ID, "pending", "", 0); err != nil {
			t.Fatal(err)
		}
		if next, err := f.s.claim(active); err != nil || next != nil {
			t.Fatalf("approval-fenced successor was claimable: %v %v", next, err)
		}
		return
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		source, task := newID(), newID()
		if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Earlier uncertain work','blocked',?)`, task, f.worker); e != nil {
			return e
		}
		if e := addMessage(tx, source, f.po, f.worker, "po", "Earlier operation.", "alpha", task); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain','{}',0)`, newID(), f.worker, task, source); e != nil {
			return e
		}
		offers, e := snapshotTransferCandidates(tx, f.po, "alpha", savedParent)
		if e != nil {
			return e
		}
		for _, offer := range offers {
			if offer.Job == old {
				t.Fatal("late scope remained eligible for transfer")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var status string
	var attempts int
	if err = f.s.db.QueryRow(`SELECT status,(SELECT count(*) FROM job_attempt_timing WHERE job_id=jobs.id) FROM jobs WHERE id=?`, old).Scan(&status, &attempts); err != nil || status != "pending" || attempts != 0 {
		t.Fatalf("old work changed: %s attempts=%d err=%v", status, attempts, err)
	}
}
