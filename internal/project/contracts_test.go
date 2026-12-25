package project

import (
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/store"
)

func initialPlan() (plan, milestone) {
	target := milestone{Number: 1, Title: "Runnable tool", Requirements: []string{"r1", "r2"}, TryIt: "go test ./..."}
	check := checkSpec{Command: "go test ./...", Timeout: 15}
	return plan{
		Revision: 1, Milestone: target,
		Parts: []partSpec{
			{ID: "p-main", Title: "Build command", Goal: "Give the command testable input", Requirements: []string{"r1"}, Check: check},
			{ID: "p-tests", Title: "Test errors", Goal: "Exercise invalid input", Requirements: []string{"r2"}, Check: check},
		},
	}, target
}

func TestPlanValidationAndParallelReadiness(t *testing.T) {
	t.Parallel()
	p, target := initialPlan()
	if err := validatePlan(p, nil, target); err != nil {
		t.Fatal(err)
	}
	ready := readyParts(p, map[string]partReceipt{})
	if len(ready) != 2 {
		t.Fatalf("independent parts should dispatch together: %+v", ready)
	}
	p.Parts[1].Dependencies = []string{"p-main"}
	if err := validatePlan(p, nil, target); err != nil {
		t.Fatal(err)
	}
	ready = readyParts(p, map[string]partReceipt{})
	if len(ready) != 1 || ready[0].ID != "p-main" {
		t.Fatalf("dependent work dispatched early: %+v", ready)
	}
	ready = readyParts(p, map[string]partReceipt{"p-main": {ID: "p-main"}})
	if len(ready) != 1 || ready[0].ID != "p-tests" {
		t.Fatalf("dependent work was not released: %+v", ready)
	}

	p.Parts[0].Dependencies = []string{"p-tests"}
	if err := validatePlan(p, nil, target); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle accepted: %v", err)
	}
}

func TestAPartStartsAgainWithTheOneItBuildsOn(t *testing.T) {
	t.Parallel()
	previous, target := initialPlan()
	previous.Parts[1].Dependencies = []string{"p-main"}
	next := previous
	next.Parts = slices.Clone(previous.Parts)
	next.Parts[0].Goal = "Correct command input handling"
	next.Revision = 2
	next.BasedOn = &previous.Revision
	next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}}
	if err := validatePlan(next, &previous, target); err != nil {
		t.Fatal(err)
	}
	next.settleChanges()
	if len(next.Changes.Keep) != 0 || !slices.Contains(next.Changes.Cancel, "p-tests") {
		t.Fatalf("a part was kept on work that changes: %+v", next.Changes)
	}
}

func TestReviewBindsToCheckedMilestoneAndRevision(t *testing.T) {
	t.Parallel()
	p, target := initialPlan()
	state := &projectState{Plan: p, Roadmap: []milestone{target}}
	output := leadTurn{Review: &review{Milestone: 1, Revision: 0, Verdict: "accept", Summary: "correct"}, Done: true}
	if err := validateReview(state, output); err == nil {
		t.Fatal("old review authorized current delivery")
	}
	output.Review.Revision = 1
	output.Done = false
	if err := validateReview(state, output); err == nil {
		t.Fatal("final review without final acceptance passed")
	}
	output.Done = true
	if err := validateReview(state, output); err != nil {
		t.Fatal(err)
	}
}

func TestPlanRepairNamesTheRejectedPartAndRetainsRequest(t *testing.T) {
	t.Parallel()
	plan, target := initialPlan()
	// Wording and coverage are the Lead's call; a duplicate id is not.
	plan.Parts[0].Title, plan.Parts[0].Goal, plan.Parts[0].Requirements = " ", "", nil
	if err := validatePlan(plan, nil, target); err != nil {
		t.Fatalf("a plan the engine can run was rejected: %v", err)
	}
	plan.Parts[1].ID = plan.Parts[0].ID
	err := validatePlan(plan, nil, target)
	if err == nil {
		t.Fatal("duplicate part id passed validation")
	}
	request := "Build two milestones for the operator's console formatter."
	repair := correctionPrompt("Intake", request, err)
	for _, want := range []string{plan.Parts[0].ID, "unique", request, "same output schema"} {
		if !strings.Contains(repair, want) {
			t.Fatalf("missing %q in repair input: %q", want, repair)
		}
	}
}

func TestAPlanUsesTheCostProfile(t *testing.T) {
	t.Parallel()
	efforts := []string{"low", "medium", "high"}
	providers := []store.ProviderStatus{
		{Provider: "codex", Models: []store.ProviderModel{{ID: "terra", Efforts: efforts}, {ID: "unlisted", Efforts: efforts}}},
		{Provider: "claude", Models: []store.ProviderModel{{ID: "sonnet", Efforts: efforts}}},
	}
	policy := costprofile.New("budget", "", store.CostProfile{}, providers)
	part := func(model, effort string) partSpec {
		return partSpec{ID: "p-one", Model: &model, Effort: &effort}
	}
	kept := part("codex:unlisted", "high")
	kept.ID = "p-kept"
	for name, tc := range map[string]struct {
		part partSpec
		fits bool
	}{
		"allowed":           {part("claude:sonnet", "medium"), true},
		"too much effort":   {part("claude:sonnet", "high"), false},
		"not in profile":    {part("codex:unlisted", "low"), false},
		"no model":          {partSpec{ID: "p-one"}, false},
		"small edit":        {partSpec{ID: "p-one", Narrow: true}, true},
		"image":             {partSpec{ID: "p-one", Image: true}, true},
		"kept from earlier": {kept, true},
	} {
		next := &plan{Parts: []partSpec{tc.part}, Changes: planChanges{Keep: []string{"p-kept"}}}
		if err := validatePlanCost(next, &policy); (err == nil) != tc.fits {
			t.Errorf("%s: %v", name, err)
		}
	}
	policy = costprofile.New("budget", "", store.CostProfile{Models: []string{"claude:sonnet"}}, providers)
	if err := validatePlanCost(&plan{Parts: []partSpec{{ID: "p-one", Narrow: true}}}, &policy); err == nil {
		t.Error("a small edit without a small-edit model was accepted")
	}
}

// The Lead writes out only the parts that are new or start again.
func TestTheAppAddsThePartsTheLeadKeeps(t *testing.T) {
	before := plan{Milestone: milestone{Number: 1}, Parts: []partSpec{{ID: "p-one", Goal: "a"}, {ID: "p-two", Goal: "b"}, {ID: "p-three"}}}
	next := plan{Milestone: milestone{Number: 1}, Parts: []partSpec{{ID: "p-new"}, {ID: "p-one", Goal: "again"}},
		Changes: planChanges{Keep: []string{"p-two"}, Cancel: []string{"p-one", "p-three"}}}
	next.fillKept(before)
	var got []string
	for _, part := range next.Parts {
		got = append(got, part.ID+" "+part.Goal)
	}
	if want := []string{"p-one again", "p-two b", "p-new "}; !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	next = plan{Milestone: milestone{Number: 2}, Parts: []partSpec{{ID: "p-new"}}, Changes: planChanges{Keep: []string{"p-two"}}}
	if next.fillKept(before); len(next.Parts) != 1 || len(next.Changes.Keep) != 0 {
		t.Fatalf("a new milestone keeps %+v", next)
	}
}
