package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

const (
	stalledBaselineIssue  = "INL-1100"
	stalledFirstIssue     = "INL-1101"
	stalledSecondIssue    = "INL-1102"
	stalledFencedIssue    = "INL-1103"
	stalledMovementOutput = "package movementcheck\n\nfunc Ready(previous, current string) bool { return previous == \"idle\" && current == \"ready\" }\n"
	stalledNetworkOutput  = "# Network contract checklist\n\n- Send one tick carrying sequence 7 in the static protocol fixture.\n- Hold the modeled remote acknowledgment at 6, then update it to 7.\n- Confirm duplicate acknowledgment 7 causes no second transition.\n- Live peers and production integration remain unverified.\n"
)

type stalledBackboneFixture struct {
	fastHandoffE2E
	grant, snapshot, parent          string
	fencedWorkerJob, fencedWorkspace string
	first, second                    string
}

func newStalledBackboneFixture(t *testing.T) stalledBackboneFixture {
	t.Helper()
	ctx := context.Background()
	f := stalledBackboneFixture{fastHandoffE2E: newFastHandoffE2E(t), grant: newID(), snapshot: newID(), first: newID(), second: newID()}
	t.Cleanup(func() { _ = f.s.Close() })
	if err := f.s.write(func(tx *sql.Tx) error {
		for _, staff := range []struct{ id, name string }{{f.first, "MovementUnitReviewer"}, {f.second, "NetworkContractReviewer"}} {
			if _, err := tx.Exec("INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')", staff.id, staff.name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startExisting := newID()
	if code := postBacklogIntake(f.s, startExisting, "Implement the authorized unrelated gameplay fixture. Use existing worker only."); code != http.StatusCreated {
		t.Fatalf("fixture Root intake: %d", code)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Unrelated original work", Body: "Implement the unrelated original fixture only."}}})
	assignment := claimBacklogStep(t, f.s, "assignment")
	completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Unrelated original worker item", Body: "Prepare the unrelated fixture in the existing worker workspace."}}})
	oldWork, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || oldWork == nil || oldWork.Kind != "work" {
		t.Fatalf("unrelated worker claim: %v", err)
	}
	f.fencedWorkerJob = oldWork.ID
	if err = f.s.runJob(ctx, fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { f.fencedWorkspace = req.Workspace; return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		if err := os.WriteFile(filepath.Join(req.Workspace, "unresolved-state.txt"), []byte("uncertain original workspace"), 0600); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{}, fmt.Errorf("synthetic transport loss after original invocation")
	}), *oldWork); err != nil {
		t.Fatal(err)
	}
	if f.fencedWorkspace == "" {
		t.Fatal("original worker never entered the normal start gate")
	}
	oldWork.Status = "running"
	// Settle the one ambiguous callback through normal recovery. Its original
	// work folder remains fenced and is never handed to a preparation worker.
	if err = f.s.runJob(ctx, fastHandoffTestRunner(nil), *oldWork); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain' AND result IS NULL", f.fencedWorkerJob)

	grantBody := "/backlog alpha --snapshot\nUse the pinned fixtures to prepare and deliver the exact rows. Preserve all holds, avoid the uncertain checkout, and let the existing project owner use our registered workers. Do not request extra approval or perform external work."
	if code := postBacklogIntake(f.s, f.grant, grantBody); code != http.StatusCreated {
		t.Fatalf("snapshot grant: %d", code)
	}
	form := url.Values{"id": {f.snapshot}, "source_project": {"fixture-data"}, "pagination_complete": {"true"}}
	for _, issue := range []struct{ id, title, brief string }{
		{stalledBaselineIssue, "Verify static fixture input", "Read static fixture input and attach the verified source excerpt."},
		{stalledFirstIssue, "Deliver movement changes", "Deliver movement implementation and production checks. Static invariant: the only fixture movement transition to Ready is idle to ready. The static inventory is independent of live production checks."},
		{stalledSecondIssue, "Deliver network checks", "Deliver connected network behavior. Static invariant: tick sequence advances to 7, acknowledgment advances from 6 to 7, and duplicate 7 is idempotent."},
		{stalledFencedIssue, "Complete fenced integration", "Complete the fenced implementation before live delivery can start."},
	} {
		for k, v := range map[string]string{"issue_id": issue.id, "revision": "r1", "title": issue.title, "status": "Open", "state_type": "unstarted", "description": issue.brief} {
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
	var plan *job
	for range 6 {
		next, err := f.s.claim(map[string]bool{root: true})
		if err != nil || next == nil {
			t.Fatalf("no initial snapshot plan: %v", err)
		}
		if next.Kind == runtimeapi.BacklogPlanKind {
			plan = next
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected job before initial snapshot plan: %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Original work remains uncertain and will not be replayed."})
	}
	if plan == nil {
		t.Fatal("no initial snapshot plan")
	}
	if err = f.s.db.QueryRow("SELECT parent_id FROM backlog_snapshots WHERE id=?", f.snapshot).Scan(&f.parent); err != nil {
		t.Fatal(err)
	}
	ready := func(issue, worker, title, brief string, deps []string) runtimeapi.Action {
		return runtimeapi.Action{Type: runtimeapi.BacklogPlanIssueAction, Project: "alpha", BacklogIssueID: issue, BacklogIssueRevision: "r1",
			BacklogDisposition: "ready", Recipient: worker, Title: title, Body: brief, DependsOn: deps}
	}
	completeBacklogStep(t, f.s, *plan, runtimeapi.Result{Actions: []runtimeapi.Action{
		ready(stalledBaselineIssue, f.first, "Verify static fixture input", "Verify the original static evidence and attach the exact file.", nil),
		ready(stalledFirstIssue, f.worker, "Deliver movement changes", "Deliver movement changes using the reviewed source inventory.", []string{stalledFencedIssue}),
		ready(stalledSecondIssue, f.worker, "Deliver network checks", "Deliver the live network checks after the motion delivery.", []string{stalledFencedIssue}),
		ready(stalledFencedIssue, f.worker, "Complete fenced integration", "Complete the existing fenced integration.", []string{stalledBaselineIssue}),
	}})
	// Finish the already-authorized receipt in a real worker callback, with
	// original evidence captured by the same attachment and review ledgers.
	accepted, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
	if err != nil || accepted == nil || accepted.Kind != "work" || accepted.Agent != f.first {
		t.Fatalf("first authorized snapshot work was not claimable: %v", err)
	}

	if err = f.s.runJob(ctx, fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		file := filepath.Join(req.Workspace, "verified-static-source.txt")
		if err := os.WriteFile(file, []byte("movement transition contracts and network invariants"), 0444); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{Text: "Verified static source input.", Attachments: []runtimeapi.Attachment{{Path: file, Name: "verified-static-source.txt", MediaType: "text/plain"}}}, nil
	}), *accepted); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("accepted source review not scheduled: %v", err)
		}
		if next.Kind == "review" && next.Task == accepted.Task {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: accepted.Agent}, {Type: "report", Body: "Accepted exact retained static source."}}})
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected fixture job %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Preserve all original delivery gates."})
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", accepted.Task)
	return f
}

func TestStalledBackboneRunsScopedPreparations(t *testing.T) {
	for _, outcome := range []string{"admit", "none", "reject", "follow-on", "repeat accepted title"} {
		t.Run(outcome, func(t *testing.T) { exerciseStalledBackbone(t, outcome) })
	}
}

func exerciseStalledBackbone(t *testing.T, outcome string) {
	t.Helper()
	f := newStalledBackboneFixture(t)
	var approved, priorReports int
	if err := f.s.db.QueryRow("SELECT count(*) FROM approvals WHERE project_id='alpha'").Scan(&approved); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow("SELECT count(*) FROM accepted_task_reports WHERE task_id IN (SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=?)", f.snapshot).Scan(&priorReports); err != nil || priorReports != 1 {
		t.Fatalf("fixture lacks the original accepted file: %d %v", priorReports, err)
	}

	snapshotState := func() string {
		t.Helper()
		var value string
		err := f.s.db.QueryRow(`SELECT group_concat(state,';') FROM (
			SELECT i.issue_id||':'||i.revision||':'||i.worker_id||':'||i.disposition||':'||COALESCE(i.child_id,'')||':'||
			 COALESCE((SELECT group_concat(prerequisite_id,',') FROM backlog_issue_dependencies WHERE snapshot_id=i.snapshot_id AND issue_id=i.issue_id),'') AS state
			FROM backlog_snapshot_issues i WHERE i.snapshot_id=? ORDER BY ordinal)`, f.snapshot).Scan(&value)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := snapshotState()
	proposals := make(chan runtimeapi.Request, 4)
	workers := make(chan runtimeapi.Request, 4)
	failures := make(chan error, 4)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("scheduler: %v", err)
		}
	}()
	var planningInvocations int
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		fail := func(format string, args ...any) (runtimeapi.Result, error) {
			err := fmt.Errorf(format, args...)
			select {
			case failures <- err:
			default:
			}
			return runtimeapi.Result{}, err
		}
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		switch {
		case req.Kind == runtimeapi.BacklogPlanKind && req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly:
			proposals <- req
			planningInvocations++
			if planningInvocations == 2 && (outcome == "follow-on" || outcome == "repeat accepted title") {
				title := "Contract fixture inputs"
				if outcome == "repeat accepted title" {
					title = "  Inventory   static movement seams "
				}
				return runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1",
					BacklogDisposition: "ready", Recipient: f.first, Title: title, Body: "Produce a standalone decision table of declared transition preconditions; do not repeat the delivered movement predicate.",
				}}}, nil
			}
			if outcome == "none" || planningInvocations > 1 {
				return runtimeapi.Result{Text: "The durable static sources are insufficient for another independent slice."}, nil
			}
			preparations := []runtimeapi.Action{
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first, Title: "Inventory static movement seams", Body: "Write a standalone code predicate for the frozen fixture transition from idle to ready. Do not execute or deliver the movement feature."},
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledSecondIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.second, Title: "Derive network contract checklist", Body: "Write a static checklist for tick sequence 7, acknowledgment 6 to 7, and duplicate 7. Do not connect peers or deliver the network feature."},
			}
			if outcome == "reject" {
				preparations[1].DependsOn = []string{stalledFencedIssue}
			}
			return runtimeapi.Result{Actions: preparations}, nil
		case req.Kind == "work":
			if outcome == "admit" && req.AgentID == f.first {
				err := f.s.write(func(tx *sql.Tx) error {
					po, err := getAgent(tx, f.po)
					if err != nil {
						return err
					}
					if err := guardStalledBacklogSliceReservation(tx, "alpha", runtimeapi.Action{ExternalIssueID: stalledFirstIssue, Title: "Unrelated deliverable", Body: "Produce a genuinely separate output."}); err != nil {
						return fmt.Errorf("distinct same-ticket scope was reserved: %w", err)
					}
					return f.s.queuePOWorkItem(tx, job{Agent: f.po, Project: "alpha", Task: f.parent, Kind: "po_followup"}, po,
						runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: stalledFirstIssue + " Inventory static movement seams",
							Body: "Produce another worker item from the same unresolved scope.", Recipient: f.second,
							ExternalIssueID: stalledFirstIssue, ExternalIssueSource: "fixture-data", ExternalIssueRole: "implementation"})
				})
				if err == nil || !strings.Contains(err.Error(), "saved independent slice already reserves this tracked deliverable") {
					return fail("ordinary assignment bypassed unsettled scope reservation: %v", err)
				}
			}
			st, err := os.Stat(req.Workspace)
			if err != nil || !st.IsDir() || req.Workspace == f.fencedWorkspace || (req.AgentID != f.first && req.AgentID != f.second) || req.TaskID == "" {
				return fail("worker opened an unauthorized or reused workspace: %s (%v)", req.Workspace, err)
			}
			workers <- req
			for _, message := range req.Context {
				if len(message.Attachments) != 0 {
					return fail("preparation received an unapproved source attachment")
				}
			}
			name, media, content := "network-contract.md", "text/markdown", stalledNetworkOutput
			if req.AgentID == f.first {
				name, media, content = "movement_contract.go", "text/plain", stalledMovementOutput
				if _, err := parser.ParseFile(token.NewFileSet(), name, content, 0); err != nil {
					return fail("generated static movement code is invalid: %v", err)
				}
			}
			for _, m := range req.Context {
				if strings.Contains(m.Text, "standalone decision table") {
					name, media, content = "decision-table.txt", "text/plain", "state,idle,ready\ninput,accepted\n"
				}
			}
			local := filepath.Join(req.Workspace, name)
			if err := os.WriteFile(local, []byte(content), 0600); err != nil {
				return fail("write own work artifact: %v", err)
			}
			return runtimeapi.Result{Text: "Completed a static preparation artifact from the frozen brief.", Attachments: []runtimeapi.Attachment{{Path: local, Name: name, MediaType: media}}}, nil

		case req.Kind == "review":
			var assigned string
			if err := f.s.db.QueryRow("SELECT agent_id FROM jobs WHERE task_id=? AND kind='work' AND status='completed'", req.TaskID).Scan(&assigned); err != nil {
				return fail("exact preparation worker receipt missing: %v", err)
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Project: "alpha", Recipient: assigned},
				{Type: "report", Project: "alpha", Body: "Accepted preparation artifact for the saved prerequisite boundary."},
			}}, nil
		default:
			return runtimeapi.Result{Text: "No other action is needed in this fixture."}, nil
		}
	})
	go func() { done <- f.s.Run(ctx, runner) }()
	receive := func(channel <-chan runtimeapi.Request) runtimeapi.Request {
		t.Helper()
		select {
		case req := <-channel:
			return req
		case err := <-failures:
			t.Fatal(err)
		case <-time.After(7 * time.Second):
			t.Fatal("scheduled work did not invoke the runner")
		}
		return runtimeapi.Request{}
	}

	plan := receive(proposals)
	if plan.AgentID != f.po || plan.TaskID != "" || plan.Workspace == f.fencedWorkspace || plan.BacklogPlan.SnapshotID != f.snapshot || len(plan.BacklogPlan.Issues) != 2 {
		t.Fatalf("incorrect autonomous preparation scope: %+v", plan.BacklogPlan)
	}
	for i, want := range []string{stalledFirstIssue, stalledSecondIssue} {
		if plan.BacklogPlan.Issues[i].ID != want || !strings.Contains(plan.BacklogPlan.Issues[i].Description, stalledFencedIssue) {
			t.Fatalf("planning hid the blocked delivery prerequisite: %+v", plan.BacklogPlan.Issues)
		}
	}
	wantRows := 0
	if outcome == "admit" || outcome == "follow-on" || outcome == "repeat accepted title" {
		wantRows = 2
		first, second := receive(workers), receive(workers)
		if first.AgentID == second.AgentID || first.TaskID == second.TaskID || first.Workspace == second.Workspace {
			t.Fatalf("independent workers shared the assignment or workspace")
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed'", plan.ID)
	waitProjectPlanCount(t, f.s, wantRows, "SELECT count(*) FROM backlog_stall_preparation_rows WHERE snapshot_id=?", f.snapshot)
	waitProjectPlanCount(t, f.s, wantRows, `SELECT count(*) FROM clean_workspace_jobs c
		JOIN jobs j ON j.id=c.job_id JOIN backlog_stall_preparation_rows p ON p.child_id=j.task_id
		WHERE p.snapshot_id=? AND c.path<>?`, f.snapshot, f.fencedWorkspace)
	for _, artifact := range []struct{ issue, name, content string }{
		{stalledFirstIssue, "movement_contract.go", stalledMovementOutput},
		{stalledSecondIssue, "network-contract.md", stalledNetworkOutput},
	} {
		want := 0
		if outcome == "admit" || outcome == "follow-on" || outcome == "repeat accepted title" {
			want = 1
		}
		waitProjectPlanCount(t, f.s, want, `SELECT count(*) FROM backlog_stall_preparation_rows p
			JOIN accepted_task_reports a ON a.task_id=p.child_id
			JOIN message_attachments linked ON linked.message_id=a.message_id
			JOIN attachments file ON file.id=linked.attachment_id AND file.name=?
			WHERE p.snapshot_id=? AND p.issue_id=? AND CAST(file.content AS TEXT)=?`, artifact.name, f.snapshot, artifact.issue, artifact.content)
	}

	wantPlans := 1
	if outcome == "admit" || outcome == "follow-on" || outcome == "repeat accepted title" {
		secondPlan := receive(proposals)
		if !strings.Contains(secondPlan.BacklogPlan.Issues[0].Description, "Inventory static movement seams") {
			t.Fatalf("later turn did not receive earlier accepted same-issue work: %+v", secondPlan.BacklogPlan.Issues)
		}
		wantPlans++
		if outcome == "follow-on" {
			followOn := receive(workers)
			if followOn.AgentID != f.first {
				t.Fatalf("follow-on used unexpected worker")
			}
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_rows p
			 JOIN accepted_task_reports a ON a.task_id=p.child_id
			 JOIN message_attachments linked ON linked.message_id=a.message_id JOIN attachments file ON file.id=linked.attachment_id
			 WHERE p.snapshot_id=? AND p.issue_id=? AND file.name='decision-table.txt'`, f.snapshot, stalledFirstIssue)
			last := receive(proposals)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed'", last.ID)
			wantPlans++
		} else {
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed'", secondPlan.ID)
			if outcome == "repeat accepted title" {
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE '%independent deliverable already has a saved work item%'", secondPlan.ID)
			}
		}
	}

	if after := snapshotState(); after != before {
		t.Fatalf("original saved delivery was changed: %q -> %q", before, after)
	}
	waitProjectPlanCount(t, f.s, approved, "SELECT count(*) FROM approvals WHERE project_id='alpha'")
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain' AND result IS NULL", f.fencedWorkerJob)
	original, err := os.ReadFile(filepath.Join(f.fencedWorkspace, "unresolved-state.txt"))
	if err != nil || string(original) != "uncertain original workspace" {
		t.Fatalf("original workspace changed: %q %v", original, err)
	}

	// Subsequent wake events for the same stable state may re-evaluate it,
	// but must not queue a fresh plan or run any of the original delivery.
	for range 3 {
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, wantPlans, "SELECT count(DISTINCT turned.job_id) FROM backlog_stall_preparation_turns turned JOIN job_attempt_timing attempt ON attempt.job_id=turned.job_id AND attempt.invoked_at IS NOT NULL WHERE turned.snapshot_id=?", f.snapshot)
	select {
	case extra := <-workers:
		t.Fatalf("unexpected extra worker invocation %s", extra.ID)
	case extra := <-proposals:
		t.Fatalf("unexpected repeated plan %s", extra.ID)
	case err := <-failures:
		t.Fatal(err)
	default:
	}
}

func TestStalledBacklogAppliesSelectedWorkWhenAnotherIssueBecomesEligible(t *testing.T) {
	f := newStalledBackboneFixture(t)
	historical := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'alpha',?,'blocked',?)",
			historical, stalledSecondIssue+" older overlapping delivery", f.po); err != nil {
			return err
		}
		return f.s.reconcileProjectWakes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	worked := make(chan runtimeapi.Request, 1)
	var planned string
	go func() {
		done <- f.s.Run(ctx, fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			switch {
			case req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly && planned == "":
				planned = req.ID
				if len(req.BacklogPlan.Issues) != 1 || req.BacklogPlan.Issues[0].ID != stalledFirstIssue {
					return runtimeapi.Result{}, fmt.Errorf("unexpected initial offer: %+v", req.BacklogPlan.Issues)
				}
				if err := f.s.write(func(tx *sql.Tx) error {
					_, err := tx.Exec("UPDATE tasks SET title='Historical record assigned to a different delivery' WHERE id=?", historical)
					return err
				}); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue,
					BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first,
					Title: "Implement an independent path predicate", Body: "Return a standalone path predicate and its input contract.",
				}}}, nil
			case req.Kind == "work":
				worked <- req
			case req.Kind == "review":
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha", Recipient: f.first}}}, nil
			}
			return runtimeapi.Result{Text: "No further preparation is needed for this fixture."}, nil
		}))
	}()
	select {
	case work := <-worked:
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_stall_preparation_rows slice
			JOIN jobs planner ON planner.id=slice.job_id AND planner.status='completed' AND COALESCE(planner.diagnostic,'')=''
			JOIN jobs worker ON worker.task_id=slice.child_id
			JOIN job_attempt_timing started ON started.job_id=worker.id AND started.invoked_at IS NOT NULL
			WHERE slice.snapshot_id=? AND slice.issue_id=? AND planner.id=? AND worker.id=?`, f.snapshot, stalledFirstIssue, planned, work.ID)
	case <-time.After(7 * time.Second):
		t.Fatal("the already-offered independent worker did not start after another issue became eligible")
	}
}

func TestStalledBacklogRejectsChangedSelectedWorkAndStaleNoOp(t *testing.T) {
	for _, change := range []string{"source", "selected issue", "selected worker", "no-op"} {
		t.Run(change, func(t *testing.T) {
			f := newStalledBackboneFixture(t)
			if err := f.s.write(func(tx *sql.Tx) error {
				offer, err := f.s.stalledBacklogOffer(tx, f.snapshot)
				if err != nil {
					return err
				}
				if len(offer.issues) != 2 || offer.issues[0].ID != stalledFirstIssue {
					return fmt.Errorf("unexpected initial offer: %+v", offer.issues)
				}
				current, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs j JOIN backlog_stall_preparation_turns t ON t.job_id=j.id WHERE t.snapshot_id=? ORDER BY j.rowid DESC LIMIT 1", f.snapshot))
				if err != nil {
					return err
				}
				if _, err := tx.Exec("UPDATE backlog_stall_preparation_turns SET state_key=? WHERE job_id=?", offer.key, current.ID); err != nil {
					return err
				}
				if err := current.decodeRequest(); err != nil {
					return err
				}
				previousSource := offer.source.id
				current.Request.BacklogPlan = &runtimeapi.BacklogPlanInput{
					PreparationOnly: true, SnapshotID: f.snapshot, ParentTaskID: offer.parent,
					Issues: offer.issues, Workers: offer.workers, StalledSourceID: &previousSource,
				}
				action := runtimeapi.Action{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha",
					BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1", BacklogDisposition: "ready",
					Recipient: f.first, Title: "Implement a distinct path predicate", Body: "Return the independent predicate."}
				result := runtimeapi.Result{Actions: []runtimeapi.Action{action}}
				issue := stalledSecondIssue
				switch change {
				case "source":
					previousSource = "superseded-source-id"
				case "selected issue":
					issue = stalledFirstIssue
				case "selected worker":
					if _, err := tx.Exec("UPDATE agents SET name=name||' changed' WHERE id=?", f.first); err != nil {
						return err
					}
				case "no-op":
					result = runtimeapi.Result{Text: "No further work is ready."}
				}
				if _, err := tx.Exec("UPDATE backlog_snapshot_issues SET description=description||' Changed evidence.' WHERE snapshot_id=? AND issue_id=?", f.snapshot, issue); err != nil {
					return err
				}
				if err := f.s.applyStalledBacklogPreparation(tx, current.job, result, nil); !errors.Is(err, errWorkflow) {
					return fmt.Errorf("changed scope result was not rejected: %v", err)
				}
				var slices int
				if err := tx.QueryRow("SELECT count(*) FROM backlog_stall_preparation_rows WHERE snapshot_id=?", f.snapshot).Scan(&slices); err != nil {
					return err
				}
				if slices != 0 {
					return fmt.Errorf("stale result queued %d slices", slices)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
