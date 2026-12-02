package service

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func reasonItem(key, title, role string) runtimeapi.Action {
	return runtimeapi.Action{Type: "queue_work_item", Recipient: "Lane", Title: title, Body: "Perform " + title + ".", PlanKey: key, ExternalIssueSource: "tracker:fixture", ExternalIssueID: "issue-1", ExternalIssueRole: role}
}

// TestNextPlanningSeesPersistedAdmissionReasons drives real admissions and
// checks that the owning PO's next ordinary planning request carries the
// stored reasons and can correct a rejected proposal without replaying work.
func TestNextPlanningSeesPersistedAdmissionReasons(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	var followups atomic.Int32
	seen := make(chan runtimeapi.Request, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "reasons", Title: "Deliver the exercise", Body: "Perform the authorized exercise."}}}, nil
		case "assignment":
			blocked := reasonItem("held", "Held deliverable", "held-role")
			blocked.PlanBlockedReason = "Needs the exact approved input first."
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Lane"}, reasonItem("first", "First deliverable", "exercise"), blocked}}, nil
		case "work":
			return runtimeapi.Result{Text: "Delivered."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case "po_followup", "po_continue":
			switch followups.Add(1) {
			case 1:
				rejected := reasonItem("stale", "Evidence with an unavailable predecessor", "stale-role")
				rejected.PlanPredecessor = "missing/row"
				return runtimeapi.Result{Actions: []runtimeapi.Action{
					reasonItem("again", "First deliverable again", "exercise"), rejected, reasonItem("next", "Next deliverable", "next-role"),
				}}, nil
			case 2:
				select {
				case seen <- req:
				default:
				}
				return runtimeapi.Result{Actions: []runtimeapi.Action{reasonItem("corrected", "Deliver the independent evidence", "stale-role")}}, nil
			}
		}
		return runtimeapi.Result{Text: "No further fixture changes."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the reasons project and deliver the exercise.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='again' AND status='applied' AND reason='Existing tracked role assignment retained.'`)
	var req runtimeapi.Request
	select {
	case req = <-seen:
	case <-time.After(12 * time.Second):
		t.Fatal("no second planning turn")
	}
	reasons := map[string]string{}
	for _, row := range req.CurrentPlanRows {
		reasons[row.Key] = row.Reason
	}
	if reasons["again"] != "Existing tracked role assignment retained." {
		t.Fatalf("dedup reason not offered: %q (rows %v)", reasons["again"], req.CurrentPlanRows)
	}
	if reasons["held"] != "Needs the exact approved input first." {
		t.Fatalf("blocker reason not offered: %q", reasons["held"])
	}
	if reasons["stale"] != "predecessor was not offered for this tracked work item" {
		t.Fatalf("admission rejection not offered: %q", reasons["stale"])
	}
	if reasons["next"] != "" {
		t.Fatalf("started row carries a reason: %q", reasons["next"])
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows r
		JOIN jobs j ON j.task_id=r.child_task_id AND j.kind='work'
		JOIN job_attempt_timing a ON a.job_id=j.id AND a.invoked_at IS NOT NULL
		WHERE r.item_key='corrected' AND r.status='applied'`)
}

func TestBoundedPlanReason(t *testing.T) {
	short := "Needs input."
	if boundedPlanReason(short) != short {
		t.Fatal("short reason changed")
	}
	long := strings.Repeat("é", maxPlanReasonBytes) // two bytes per rune
	got := boundedPlanReason(long)
	if !strings.HasSuffix(got, "…") || len(got) > maxPlanReasonBytes || !strings.HasPrefix(long, strings.TrimSuffix(got, "…")) {
		t.Fatalf("bounded reason invalid: %d bytes", len(got))
	}
}
