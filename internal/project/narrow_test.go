package project

import (
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestVerifiedWorkerNarrowRequiresFirstAttemptCheckedScope(t *testing.T) {
	tests := []struct {
		name   string
		change func(*projectState, *workspace.Delivery, *checks.Result)
	}{
		{name: "clean named repository"},
		{name: "missing worker proof", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) {
			for id, item := range s.Completed {
				item.WorkerObservedProof = false
				s.Completed[id] = item
			}
		}},
		{name: "explicit review", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) {
			s.Request += " Have another person inspect the changes."
			s.AllowCheckedDelivery = false
		}},
		{name: "paid repair", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) { s.Turns++ }},
		{name: "new revision", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) { s.Plan.Revision++ }},
		{name: "different integration tip", change: func(_ *projectState, candidate *workspace.Delivery, _ *checks.Result) {
			candidate.Tip = "unchecked-integration"
		}},
		{name: "target advanced", change: func(_ *projectState, candidate *workspace.Delivery, _ *checks.Result) {
			candidate.Parent = "new-target-tip"
		}},
		{name: "old final receipt", change: func(_ *projectState, _ *workspace.Delivery, final *checks.Result) {
			final.TreeID = "prior-candidate"
		}},
		{name: "superficial check", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) {
			s.Plan.Parts[0].Check.Command = "grep -q main main.go"
		}},
		{name: "prior attempt lacks proof", change: func(s *projectState, _ *workspace.Delivery, _ *checks.Result) {
			id := s.Plan.Parts[0].ID
			part := s.Completed[id]
			part.NarrowWorkerCheck = nil
			s.Completed[id] = part
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := workspace.Project{Folder: "/private/tmp/Existing Tool"}
			plan, target := initialPlan()
			plan.Parts = plan.Parts[:1]
			spec := &plan.Parts[0]
			spec.Narrow = true
			spec.Requirements = target.Requirements
			check := func(tree, command string) checks.Result {
				exit := 0
				return checks.Result{TreeID: tree, Command: command, Passed: true, ExitCode: &exit}
			}
			worktree := workspace.Worktree{Project: repository, Base: "initial"}
			worker := check("scoped", spec.Check.Command)
			state := &projectState{
				Request:    "Work in \"/private/tmp/Existing Tool\"\nAdd a flag that prints the tool version.",
				Repository: repository, Anchor: "initial", Plan: plan, Roadmap: []milestone{target}, Turns: 1, AllowCheckedDelivery: true,
				Completed: map[string]partReceipt{spec.ID: {
					Attempt: worktree, AttemptHead: "scoped", AttemptNumber: 1, NarrowWorkerCheck: &worker, WorkerObservedProof: true,
					Integration: workspace.Integration{Worktree: worktree, Commit: "combined"},
					Check:       check("scoped", spec.Check.Command),
				}},
			}
			candidate := workspace.Delivery{Anchor: "initial", Parent: "initial", Tip: "combined", Candidate: "delivery"}
			final := check("delivery", spec.Check.Command)
			if test.change != nil {
				test.change(state, &candidate, &final)
			}
			if got, want := verifiedWorkerNarrow(state, candidate, final), test.change == nil; got != want {
				t.Fatalf("checked narrow delivery eligible = %t, want %t", got, want)
			}
		})
	}
}
