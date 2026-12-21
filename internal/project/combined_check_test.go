package project

import (
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestPreliminaryCheckRequiresIdenticalIntegratedReceipt(t *testing.T) {
	p, _ := initialPlan()
	p.Parts = p.Parts[:1]
	spec := p.Check
	exit := 0
	part := partReceipt{
		CombinedCheckSpec: &spec,
		Integration:       workspace.Integration{Commit: "integrated"},
		Check:             checks.Result{TreeID: "integrated", Command: spec.Command, Passed: true, ExitCode: &exit},
	}
	state := &projectState{Plan: p, Completed: map[string]partReceipt{p.Parts[0].ID: part}}
	if !hasEquivalentCombinedCheck(state, "integrated", 0) {
		t.Fatal("expected to reuse the equivalent clean integrated check")
	}
	if hasEquivalentCombinedCheck(state, "new-tip", 0) || hasEquivalentCombinedCheck(state, "integrated", 1) {
		t.Fatal("cannot reuse for different commit or preparation")
	}
	state.Plan.Check.Timeout++
	if hasEquivalentCombinedCheck(state, "integrated", 0) {
		t.Fatal("cannot reuse when the timeout differs")
	}
	state.Plan.Check.Timeout--
	part.CombinedCheckSpec = nil
	state.Completed[p.Parts[0].ID] = part
	if hasEquivalentCombinedCheck(state, "integrated", 0) {
		t.Fatal("cannot infer equivalence from an old receipt")
	}
}
