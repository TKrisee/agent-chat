package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const (
	approvalScopeMarker = "is a settled decision for exactly the scope it names"
	poOwnerMarker       = "Every next step stays with an existing Agent Chat owner: the operator, Root, you or a registered project worker."
	rootOwnerMarker     = "Every next step stays with an existing Agent Chat owner: the operator, you or the appointed project PO."
)

func TestOwnerGuidanceText(t *testing.T) {
	for _, g := range []string{poOwnerGuidance, rootOwnerGuidance} {
		for _, want := range []string{
			approvalScopeMarker,
			"It does not lift other gates (rights, spending, publishing, release)",
			"When a step depends on evidence or access controlled outside this team, name the exact evidence or access needed and appoint the ",
			"never hand the step to, hold on, or wait for an outside team, department or person as its owner.",
			"When only the operator can act, ask the operator one concrete question with options.",
		} {
			if !strings.Contains(g, want) {
				t.Fatalf("owner guidance lacks %q:\n%s", want, g)
			}
		}
	}
	if !strings.HasPrefix(poOwnerGuidance, approvalScopeGuidance) || !strings.HasPrefix(rootOwnerGuidance, approvalScopeGuidance) {
		t.Fatal("owner guidance lost its approval scope prefix")
	}
	if !strings.Contains(poOwnerGuidance, poOwnerMarker) || strings.Contains(poOwnerGuidance, rootOwnerMarker) ||
		!strings.Contains(poOwnerGuidance, "appoint the registered worker (or yourself) who will obtain it or escalate it") {
		t.Fatal("PO owner guidance names the wrong owners")
	}
	if !strings.Contains(rootOwnerGuidance, rootOwnerMarker) || strings.Contains(rootOwnerGuidance, poOwnerMarker) ||
		!strings.Contains(rootOwnerGuidance, "appoint the PO (or yourself) to obtain it or escalate it") {
		t.Fatal("Root owner guidance names the wrong owners")
	}
}

func TestOwnerGuidancePresentForRootRoutingTurns(t *testing.T) {
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
	}{
		{"operator_message", rootRequest("operator_message", false)},
		{"approval_approved", rootRequest("approval_approved", false)},
		{"task_blocked", rootRequest("task_blocked", false)},
		{"task_blocked local hold supervisor", rootRequest("task_blocked", true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prompt(c.req)
			if strings.Count(text, rootOwnerMarker) != 1 || strings.Count(text, approvalScopeMarker) != 1 || strings.Contains(text, poOwnerMarker) {
				t.Fatalf("Root owner guidance missing, duplicated or mixed:\n%s", text)
			}
		})
	}
}

func TestOwnerGuidancePresentForPOTaskTurns(t *testing.T) {
	parent := ordinaryProjectRequest("po", "review")
	parent.ParentPlanning = true
	planning := planningRequest("assignment")
	delta := planningRequest("po_followup")
	delta.DeltaPlanning = true
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
	}{
		{"assignment", ordinaryProjectRequest("po", "assignment")},
		{"po_continue", ordinaryProjectRequest("po", "po_continue")},
		{"po_followup", ordinaryProjectRequest("po", "po_followup")},
		{"review", ordinaryProjectRequest("po", "review")},
		{"approval_approved", ordinaryProjectRequest("po", "approval_approved")},
		{"parent planning review", parent},
		{"initial planning", planning},
		{"delta planning", delta},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prompt(c.req)
			if strings.Count(text, poOwnerMarker) != 1 || strings.Count(text, approvalScopeMarker) != 1 || strings.Contains(text, rootOwnerMarker) {
				t.Fatalf("PO owner guidance missing, duplicated or mixed:\n%s", text)
			}
		})
	}
}

func TestOwnerGuidanceAbsentOutsideScope(t *testing.T) {
	po := func(kind string, mutate func(*runtimeapi.Request)) runtimeapi.Request {
		req := ordinaryProjectRequest("po", kind)
		mutate(&req)
		return req
	}
	root := func(kind string, mutate func(*runtimeapi.Request)) runtimeapi.Request {
		req := rootRequest(kind, false)
		mutate(&req)
		return req
	}
	none := func(*runtimeapi.Request) {}
	for _, c := range []struct {
		name string
		req  runtimeapi.Request
	}{
		{"worker work", ordinaryProjectRequest("worker", "work")},
		{"worker operator_message", ordinaryProjectRequest("worker", "operator_message")},
		{"worker approval_approved", ordinaryProjectRequest("worker", "approval_approved")},
		{"root backlog", rootRequest("root_backlog", false)},
		{"root independent backlog", rootRequest("root_independent_backlog", false)},
		{"root coordination", rootRequest("root_coordination", false)},
		{"root approval_denied", rootRequest("approval_denied", false)},
		{"root independent parent outcome", root("task_blocked", func(r *runtimeapi.Request) { r.IndependentParentOutcome = true })},
		{"po operator_message", po("operator_message", none)},
		{"po project_message", po("project_message", none)},
		{"po approval_denied", po("approval_denied", none)},
		{"po evidence", po("po_evidence", none)},
		{"po hold investigation", po("po_hold_investigation", none)},
		{"po uncertain evidence", po("po_uncertain_evidence", none)},
		{"po coordination", po("po_coordination", func(r *runtimeapi.Request) { r.POCoordination = true })},
		{"po intake", po("assignment", func(r *runtimeapi.Request) { r.POIntake = true })},
		{"po review batch", po("review", func(r *runtimeapi.Request) { r.ReviewBatch = []runtimeapi.ReviewBatchItem{{}} })},
		{"po fast handoff", po("po_continue", func(r *runtimeapi.Request) { r.FastHandoff = true })},
		{"po report only", po("po_followup", func(r *runtimeapi.Request) { r.ReportOnly = true })},
		{"po child receipt only", po("review", func(r *runtimeapi.Request) { r.ChildReceiptOnly = true })},
		{"po child hold review", po("review", func(r *runtimeapi.Request) { r.ChildHoldReview = true })},
		{"po parent hold progress review", po("review", func(r *runtimeapi.Request) { r.ParentHoldProgressReview = true })},
		{"po independent review isolation", po("review", func(r *runtimeapi.Request) { r.IndependentReviewIsolation = true })},
		{"po independent continuation isolation", po("po_continue", func(r *runtimeapi.Request) { r.IndependentPOContinuationIsolation = true })},
		{"po independent parent outcome", po("po_followup", func(r *runtimeapi.Request) { r.IndependentParentOutcome = true })},
		{"po isolated direct assignment", isolatedAssignmentRequest(ordinaryProjectRequest("po", "assignment"))},
		{"po plan retirement only", po("po_followup", func(r *runtimeapi.Request) {
			r.PlanRetirementOnly = true
			r.PlanRetirementRows = []runtimeapi.PlanRetirementRow{{Reference: retirementRef, Title: "Earlier row", Status: "blocked"}}
		})},
		{"po without task", po("assignment", func(r *runtimeapi.Request) { r.TaskID = "" })},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := prompt(c.req)
			if strings.Contains(text, approvalScopeMarker) || strings.Contains(text, poOwnerMarker) || strings.Contains(text, rootOwnerMarker) {
				t.Fatalf("owner guidance leaked into an excluded turn:\n%s", text)
			}
		})
	}
}
