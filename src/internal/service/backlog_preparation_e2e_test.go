package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotPreparationRunsIndependentlyAndPreservesDeliveryGates(t *testing.T) {
	for _, mode := range []string{"parallel", "independent mention", "explicit prerequisite", "missing preparation artifact", "duplicate preparation", "mixed dependency cycle", "fenced preparer"} {
		t.Run(mode, func(t *testing.T) { exerciseSnapshotPreparation(t, mode) })
	}
}

func exerciseSnapshotPreparation(t *testing.T, mode string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	preparer := newID()
	if _, err := f.s.db.Exec("INSERT INTO agents VALUES(?,'Preparer','worker','alpha','model','medium')", preparer); err != nil {
		t.Fatal(err)
	}
	grant, snapshot := newID(), newID()
	h := f.s.Handler(nil)
	r := httptest.NewRequest("POST", "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","text":"/backlog alpha --snapshot\nPrepare and deliver the authorized fixture scope."}`, grant)))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatalf("grant: %d %s", w.Code, w.Body.String())
	}
	form := url.Values{"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-1100", "INL-1101"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": issue, "status": "Open", "state_type": "unstarted", "description": "Authorized fixture."} {
			form.Add(k, v)
		}
	}
	r = httptest.NewRequest("POST", "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 202 {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body.String())
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	prep := runtimeapi.Action{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: "INL-1100", BacklogIssueRevision: "r1",
		BacklogDisposition: "ready", Recipient: preparer, Title: "Inventory source inputs", Body: "Produce a read-only inventory of distinct inputs."}
	deliver := runtimeapi.Action{Type: runtimeapi.BacklogPlanIssueAction, Project: "alpha", BacklogIssueID: "INL-1100", BacklogIssueRevision: "r1",
		BacklogDisposition: "ready", Recipient: f.worker, Title: "Deliver the fixture result", Body: "Produce and verify the actual fixture result."}
	if mode == "explicit prerequisite" || mode == "missing preparation artifact" || mode == "mixed dependency cycle" {
		deliver.DependsOn = []string{"prep:INL-1100"}
	}
	if mode == "mixed dependency cycle" {
		prep.DependsOn = []string{"INL-1101"}
	}
	downstream := deliver
	downstream.BacklogIssueID = "INL-1101"
	downstream.Title = "Use the delivered fixture"
	downstream.Body = "Accept only the completed delivery result as the input."
	downstream.DependsOn = []string{"INL-1100"}
	if mode == "independent mention" {
		prep.Title = "Inventory possible INL-1101 inputs"
		downstream.DependsOn = nil
	}
	actions := []runtimeapi.Action{prep, deliver, downstream}
	if mode == "duplicate preparation" {
		actions = append(actions, prep)
	}
	rejected := mode == "duplicate preparation" || mode == "mixed dependency cycle"
	if mode == "fenced preparer" {
		if _, err := f.s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at)
		 VALUES(?,?,'alpha',?,'work','uncertain','{}',0)`, newID(), preparer, grant); err != nil {
			t.Fatal(err)
		}
	}

	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: actions})
	if mode == "independent mention" {
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1101' AND child_id IS NOT NULL", snapshot)
		return
	}
	if rejected {
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_issue_preparations WHERE snapshot_id=?", snapshot)
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition<>''", snapshot)
		return
	}
	if mode == "fenced preparer" {
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_issue_preparations WHERE snapshot_id=? AND child_id IS NULL AND reason<>''", snapshot)
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE agent_id=? AND status='uncertain'", preparer)
		job := claimBacklogStep(t, f.s, "work")
		if job.Agent != f.worker {
			t.Fatalf("independent delivery has wrong worker: %s", job.Agent)
		}
		return
	}

	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_issue_preparations WHERE snapshot_id=? AND revision='r1' AND child_id IS NOT NULL", snapshot)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1101' AND child_id IS NOT NULL", snapshot)
	if mode == "explicit prerequisite" {
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1100' AND child_id IS NOT NULL", snapshot)
	}
	prepared := claimBacklogStep(t, f.s, "work")
	if prepared.Agent != preparer {
		t.Fatalf("wrong preparation worker %s", prepared.Agent)
	}
	var deliveryJob *job
	if mode == "parallel" {
		var err error
		deliveryJob, err = f.s.claim(map[string]bool{preparer: true})
		if err != nil || deliveryJob == nil || deliveryJob.Kind != "work" || deliveryJob.Agent != f.worker || deliveryJob.Task == prepared.Task {
			t.Fatalf("parallel delivery failed to claim: %v", err)
		}
	}
	const preparationContent = "Preparation artifact: independently verified fixture input."
	withEvidence := mode == "explicit prerequisite" || mode == "missing preparation artifact"
	if withEvidence {
		err := f.s.runJob(context.Background(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			path := filepath.Join(req.Workspace, "prepared.txt")
			if err := os.WriteFile(path, []byte(preparationContent), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			checks := filepath.Join(req.Workspace, "checks.txt")
			if err := os.WriteFile(checks, []byte("Exact preparation checks."), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Text: "Scoped preparation evidence.", Attachments: []runtimeapi.Attachment{
				{Path: path, Name: "prepared.txt", MediaType: "text/plain"},
				{Path: checks, Name: "checks.txt", MediaType: "text/plain"},
			}}, nil
		}), prepared)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		completeBacklogStep(t, f.s, prepared, runtimeapi.Result{Text: "Scoped preparation evidence."})
	}
	// The parallel delivery may already be submitted. Its lane is independent
	// and recovery can otherwise be eligible on a slower platform.
	workerLanes := map[string]bool{preparer: true, f.worker: true}
	reviewPrep, err := f.s.claim(workerLanes)
	if err != nil || reviewPrep == nil || reviewPrep.Kind != "review" || reviewPrep.Task != prepared.Task {
		t.Fatalf("preparation review not claimable in the PO lane: %v", err)
	}
	completeBacklogStep(t, f.s, *reviewPrep, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: preparer}, {Type: "report", Body: "Accepted preparation inventory."},
	}})
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_issue_preparations prep JOIN accepted_task_reports r ON r.task_id=prep.child_id
  WHERE prep.snapshot_id=? AND prep.issue_id='INL-1100' AND r.job_id=?`, snapshot, reviewPrep.ID)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1101' AND child_id IS NOT NULL", snapshot)
	if withEvidence {
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.admitBacklogReady(tx, snapshot) }); err != nil {
			t.Fatal(err)
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM backlog_preparation_delivery_inputs e
			JOIN backlog_snapshot_issues i ON i.child_id=e.child_id WHERE i.snapshot_id=?`, snapshot)
	}
	if deliveryJob == nil {
		var err error
		deliveryJob, err = f.s.claim(map[string]bool{f.po: true})
		if err != nil || deliveryJob == nil || deliveryJob.Kind != "work" || deliveryJob.Agent != f.worker || deliveryJob.Task == prepared.Task {
			t.Fatalf("delivery failed to claim after accepted explicit preparation: %v", err)
		}
	}
	if withEvidence {
		var report, artifact string
		if err := f.s.db.QueryRow(`SELECT e.report_id,w.attachment_id FROM backlog_preparation_delivery_inputs e
			JOIN worker_reference_inputs w ON w.source_id=e.source_id JOIN attachments a ON a.id=w.attachment_id
   WHERE e.source_id=? AND a.name='prepared.txt'`, deliveryJob.Source).Scan(&report, &artifact); err != nil {
			t.Fatal(err)
		}
		started := false
		err := f.s.runJob(context.Background(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if !strings.Contains(req.Instructions, report) || !strings.Contains(req.Instructions, "Accepted preparation inventory.") {
				return runtimeapi.Result{}, fmt.Errorf("delivery lacks exact accepted preparation report")
			}
			paths := make(map[string]string)
			for _, msg := range req.Context {
				if msg.ID != deliveryJob.Source {
					continue
				}
				if len(msg.Attachments) != 2 {
					return runtimeapi.Result{}, fmt.Errorf("incorrect preparation artifact selection")
				}
				for _, ref := range msg.Attachments {
					paths[ref.Name] = ref.Path
					if ref.Name == "prepared.txt" && ref.ID != artifact {
						return runtimeapi.Result{}, fmt.Errorf("wrong preparation artifact")
					}
				}
			}
			if mode == "missing preparation artifact" {
				if err := os.Remove(paths["checks.txt"]); err != nil {
					return runtimeapi.Result{}, err
				}
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			content, err := os.ReadFile(paths["prepared.txt"])
			if err != nil || string(content) != preparationContent {
				return runtimeapi.Result{}, fmt.Errorf("prepared file not readable as delivered: %v", err)
			}
			checks, err := os.ReadFile(paths["checks.txt"])
			if err != nil || string(checks) != "Exact preparation checks." {
				return runtimeapi.Result{}, fmt.Errorf("delivery could not read staged preparation checks: %v", err)
			}
			return runtimeapi.Result{Text: "Actual delivery evidence."}, nil
		}), *deliveryJob)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "missing preparation artifact" {
			if started {
				t.Fatal("delivery started with missing preparation artifact")
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE '%worker reference%'", deliveryJob.ID)
			return
		}
		if !started {
			var diagnostic string
			_ = f.s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", deliveryJob.ID).Scan(&diagnostic)
			t.Fatalf("delivery did not start with accepted preparation evidence: %s", diagnostic)
		}
	} else {
		completeBacklogStep(t, f.s, *deliveryJob, runtimeapi.Result{Text: "Actual delivery evidence."})
	}
	// First PO turn may be the ordinary parent wake triggered by the prep review.
	for range 4 {
		next, err := f.s.claim(workerLanes)
		if err != nil || next == nil {
			t.Fatalf("delivery review not claimable: %v", err)
		}
		if next.Kind == "review" && next.Task == deliveryJob.Task {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted full delivery."},
			}})
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected %s before delivery review", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Continue already authorized saved work."})
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-1101' AND child_id IS NOT NULL", snapshot)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/projects/alpha/backlog-snapshot", nil))
	check := exec.Command("jq", "-e", `any(.items[]; .issue_id=="INL-1100" and .preparation.child_status=="completed"
  and (.preparation.accepted_report_id|length)>0 and .child_id!=.preparation.child_id)`)
	check.Stdin = w.Body
	if err := check.Run(); w.Code != 200 || err != nil {
		t.Fatalf("snapshot evidence HTTP %d: %v", w.Code, err)
	}
}
