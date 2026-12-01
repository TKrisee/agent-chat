package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const (
	trackerStewardshipMarker = "keep that exact issue truthful"
	trackerWorkMarker        = "the ordinary work described by that issue is authorized within the assigned scope"
)

func ordinaryPORequest(kind string) runtimeapi.Request {
	return runtimeapi.Request{
		Role: "po", Kind: kind, ProjectID: "project", TaskID: "task", AgentID: "po",
		Context: []runtimeapi.Message{{ID: "m1", Sender: "root", Text: "assignment"}},
	}
}

func TestTrackerStewardshipGuidanceText(t *testing.T) {
	want := "\nWhen a tracked issue's work has demonstrably begun — shown by a worker receipt or recorded outcome for that exact registered issue already present in this context, not by a planned, queued, proposed or same-response action — and your authorized tracker tools are available within this assignment's write scope, keep that exact issue truthful. An ordinary unstarted issue (for example backlog or to-do) may move to the team's started state. Preserve any more advanced or terminal state and any explicit operator decision or hold; never move an issue backward and never mark it done. Move an issue to the team's review state only when the whole ticket's own deliverable is ready for that review and supported by existing verified evidence; an accepted child receipt, a diagnostic or partial receipt, or an acceptance or assignment you propose in this same response does not by itself establish that, and such work stays in progress. Add a comment only for new, exact evidence (artifact, validation result, remaining open item) and do not repeat an earlier comment. Preserving existing tracker history means not deleting or rewriting prior entries; scoped new status and comment updates within this assignment are allowed. Report the read-back you observed, or the exact tool or approval failure, in your report or progress; never claim an update you did not observe and do not speculatively retry after an approval or ambiguous tool failure. If no tracker tool is available, make no tracker change and say so.\n"
	want = "\nYou are the current appointed Agent Chat PO responsible for this app assignment. Provider collaboration and coding subagents have their own separate restrictions. " + strings.TrimPrefix(want, "\n")
	if trackerStewardshipGuidance != want {
		t.Fatalf("tracker stewardship guidance text changed:\n%q", trackerStewardshipGuidance)
	}
}

func TestTrackerStewardshipPresentForOrdinaryPOContinuations(t *testing.T) {
	for _, kind := range []string{"review", "po_followup", "po_continue"} {
		t.Run(kind, func(t *testing.T) {
			req := ordinaryPORequest(kind)
			if !trackerStewardshipAllowed(req) {
				t.Fatal("stewardship not allowed")
			}
			text := prompt(req)
			if n := strings.Count(text, trackerStewardshipGuidance); n != 1 {
				t.Fatalf("stewardship guidance count = %d, want 1", n)
			}
		})
	}
}

func TestTrackerStewardshipAbsentOutsideOrdinaryPOContinuations(t *testing.T) {
	cases := map[string]func(*runtimeapi.Request){
		"po assignment":               func(r *runtimeapi.Request) { r.Kind = "assignment" },
		"worker":                      func(r *runtimeapi.Request) { r.Role, r.Kind = "worker", "work" },
		"worker review kind":          func(r *runtimeapi.Request) { r.Role = "worker" },
		"root operator message":       func(r *runtimeapi.Request) { r.Role, r.Kind, r.TaskID = "root", "operator_message", "" },
		"fast handoff":                func(r *runtimeapi.Request) { r.FastHandoff = true },
		"report only":                 func(r *runtimeapi.Request) { r.ReportOnly = true },
		"child receipt only":          func(r *runtimeapi.Request) { r.ChildReceiptOnly = true },
		"child hold review":           func(r *runtimeapi.Request) { r.ChildHoldReview = true },
		"parent hold progress review": func(r *runtimeapi.Request) { r.ParentHoldProgressReview = true },
		"review batch": func(r *runtimeapi.Request) {
			r.ReviewBatch = []runtimeapi.ReviewBatchItem{{TaskID: "child"}}
		},
		"independent review isolation":          func(r *runtimeapi.Request) { r.IndependentReviewIsolation = true },
		"independent po continuation isolation": func(r *runtimeapi.Request) { r.IndependentPOContinuationIsolation = true },
		"independent parent outcome":            func(r *runtimeapi.Request) { r.IndependentParentOutcome = true },
		"isolated direct assignment":            func(r *runtimeapi.Request) { r.IsolatedDirectAssignment = true },
		"backlog plan kind":                     func(r *runtimeapi.Request) { r.Kind = runtimeapi.BacklogPlanKind },
		"empty task":                            func(r *runtimeapi.Request) { r.TaskID = "" },
		"empty project":                         func(r *runtimeapi.Request) { r.ProjectID = "" },
	}
	for _, kind := range []string{"review", "po_followup", "po_continue"} {
		for name, mutate := range cases {
			t.Run(kind+"/"+name, func(t *testing.T) {
				req := ordinaryPORequest(kind)
				mutate(&req)
				if trackerStewardshipAllowed(req) {
					t.Fatal("stewardship allowed")
				}
				if text := prompt(req); strings.Contains(text, trackerStewardshipMarker) {
					t.Fatal("unexpected tracker stewardship guidance")
				}
			})
		}
	}
}

func TestTrackerWorkGuidancePlacementUnchanged(t *testing.T) {
	present := map[string]runtimeapi.Request{
		"po assignment":         ordinaryPORequest("assignment"),
		"po continue":           ordinaryPORequest("po_continue"),
		"po followup":           ordinaryPORequest("po_followup"),
		"root operator message": {Role: "root", Kind: "operator_message"},
	}
	for name, req := range present {
		t.Run("present/"+name, func(t *testing.T) {
			text := prompt(req)
			if n := strings.Count(text, trackerWorkMarker); n != 1 {
				t.Fatalf("tracker work guidance count = %d, want 1", n)
			}
			if i := strings.Index(text, trackerStewardshipMarker); i >= 0 && i < strings.Index(text, trackerWorkMarker) {
				t.Fatal("stewardship guidance precedes tracker work guidance")
			}
			if trackerStewardshipAllowed(req) {
				want := trackerWorkGuidance + trackerStewardshipGuidance
				if !strings.Contains(text, want) {
					t.Fatal("stewardship guidance does not directly follow tracker work guidance")
				}
			}
		})
	}
	withFlag := func(kind string, mutate func(*runtimeapi.Request)) runtimeapi.Request {
		req := ordinaryPORequest(kind)
		mutate(&req)
		return req
	}
	absent := map[string]runtimeapi.Request{
		"po review":                    ordinaryPORequest("review"),
		"worker work":                  {Role: "worker", Kind: "work", ProjectID: "project", TaskID: "task"},
		"po continue fast handoff":     withFlag("po_continue", func(r *runtimeapi.Request) { r.FastHandoff = true }),
		"po followup report only":      withFlag("po_followup", func(r *runtimeapi.Request) { r.ReportOnly = true }),
		"po followup child receipt":    withFlag("po_followup", func(r *runtimeapi.Request) { r.ChildReceiptOnly = true }),
		"po continue child hold":       withFlag("po_continue", func(r *runtimeapi.Request) { r.ChildHoldReview = true }),
		"po continue parent hold":      withFlag("po_continue", func(r *runtimeapi.Request) { r.ParentHoldProgressReview = true }),
		"po continue review isolation": withFlag("po_continue", func(r *runtimeapi.Request) { r.IndependentReviewIsolation = true }),
		"po continue isolation":        withFlag("po_continue", func(r *runtimeapi.Request) { r.IndependentPOContinuationIsolation = true }),
		"po continue parent outcome":   withFlag("po_continue", func(r *runtimeapi.Request) { r.IndependentParentOutcome = true }),
		"po assignment isolated":       withFlag("assignment", func(r *runtimeapi.Request) { r.IsolatedDirectAssignment = true }),
		"po continue empty project":    withFlag("po_continue", func(r *runtimeapi.Request) { r.ProjectID = "" }),
		"po continue empty task":       withFlag("po_continue", func(r *runtimeapi.Request) { r.TaskID = "" }),
		"po continue review batch": withFlag("po_continue", func(r *runtimeapi.Request) {
			r.ReviewBatch = []runtimeapi.ReviewBatchItem{{TaskID: "child"}}
		}),
	}
	for name, req := range absent {
		t.Run("absent/"+name, func(t *testing.T) {
			if text := prompt(req); strings.Contains(text, trackerWorkMarker) {
				t.Fatal("unexpected tracker work guidance")
			}
		})
	}
}
