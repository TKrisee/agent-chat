package project

import (
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
)

func initialPlan() (plan, milestone) {
	target := milestone{Number: 1, Title: "Runnable tool", Requirements: []string{"r1", "r2"}, TryIt: "go test ./..."}
	check := checkSpec{Command: "go test ./...", Timeout: 15}
	return plan{
		Revision: 1, Milestone: target, Check: check, Changes: planChanges{Add: []string{"p-main", "p-tests"}},
		Parts: []partSpec{
			{ID: "p-main", Title: "Build command", Goal: "Give the command testable input", Requirements: []string{"r1"}, Check: check},
			{ID: "p-tests", Title: "Test errors", Goal: "Exercise invalid input", Requirements: []string{"r2"}, Check: check},
		},
	}, target
}

func TestPlanValidationAndParallelReadiness(t *testing.T) {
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
	p.Parts[0].Dependencies = nil
	p.Parts[1].Requirements = []string{"r1"}
	if err := validatePlan(p, nil, target); err == nil || !strings.Contains(err.Error(), "uncovered requirement r2") {
		t.Fatalf("uncovered requirement accepted: %v", err)
	}
}

func TestChangedDependencyInvalidatesKeptWork(t *testing.T) {
	previous, target := initialPlan()
	previous.Parts[1].Dependencies = []string{"p-main"}
	next := previous
	next.Parts = slices.Clone(previous.Parts)
	next.Parts[0].Goal = "Correct command input handling"
	next.Revision = 2
	next.BasedOn = &previous.Revision
	next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}, Add: []string{"p-main"}}
	err := validatePlan(next, &previous, target)
	if err == nil || !strings.Contains(err.Error(), "cannot be kept") {
		t.Fatalf("dependent result was retained across a changed input: %v", err)
	}
	next.Changes = planChanges{Cancel: []string{"p-main", "p-tests"}, Add: []string{"p-main", "p-tests"}}
	if err := validatePlan(next, &previous, target); err != nil {
		t.Fatal(err)
	}
}

func TestReviewBindsToCheckedMilestoneAndRevision(t *testing.T) {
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

func TestPlanRepairExplainsAllRejectedPartFieldsAndRetainsRequest(t *testing.T) {
	plan, target := initialPlan()
	plan.Parts[0].ID = "p-before-error"
	plan.Parts[0].Title = " "
	plan.Parts[0].Goal = ""
	plan.Parts[0].Requirements = nil
	plan.Parts[1].ID = plan.Parts[0].ID
	err := validatePlan(plan, nil, target)
	if err == nil {
		t.Fatal("invalid parts passed validation")
	}
	request := "Build two milestones for the operator's console formatter."
	repair := correctionPrompt("Intake", request, err)
	for _, want := range []string{
		"plan.parts[0].title", "plan.parts[0].goal", "plan.parts[0].requirements",
		"plan.parts[1].id", "duplicates plan.parts[0].id", request, "same output schema",
	} {
		if !strings.Contains(repair, want) {
			t.Fatalf("missing %q in repair input: %q", want, repair)
		}
	}
}

func TestToolchainDetectsStandaloneGoCheckInsideShellSubstitution(t *testing.T) {
	folder := t.TempDir() // A parallel standalone Go test need not contain go.mod.
	command := `set -eu; export GO111MODULE=off; output=$(go test -count=1 -v -run '^TestUsageExamples$' usage_test.go); printf '%s\n' "$output" | grep -q '^--- PASS: TestUsageExamples '`
	if got := toolchain(folder, command); got != checks.ToolchainGo {
		t.Fatalf("standalone Go check selected %s toolchain", got)
	}
	if got := toolchain(folder, `output=$(node --test); test -n "$output"`); got != checks.ToolchainNode {
		t.Fatalf("Node check selected %s toolchain", got)
	}
}

func TestCheckRejectsSourceMatchingAndFileExistenceOnly(t *testing.T) {
	for _, cmd := range []string{
		`grep -Fq 'id="remaining"' site/index.html`,
		`grep -Fq '#remaining' "site files/app.js"`,
		`cat 'site files/app.js' | grep -Fq '#remaining'`,
		`test -f "site files/index.html"`,
		`[ -f site/index.html ]`,
	} {
		if err := validateCheck(checkSpec{Command: cmd, Timeout: 30}); err == nil {
			t.Errorf("accepted a superficial check: %s", cmd)
		}
	}
	for _, cmd := range []string{
		`node site/app.js | grep -Fq 'one item remaining'`,
		`node app.js | grep -Fxq 'result.js'`,
		`go run ./cmd | grep -Fxq 'file.go'`,
		`test -f site/index.html && node --test`,
		`go run ./cmd/greeter | grep -Fxq 'Hello, world!'`,
	} {
		if err := validateCheck(checkSpec{Command: cmd, Timeout: 30}); err != nil {
			t.Errorf("rejected a functional check %s: %v", cmd, err)
		}
	}
}

func TestPlanCostRequiresExplicitSupportedAssignments(t *testing.T) {
	profile := &store.CostProfile{
		Models:    []string{"codex:economy", "claude:regular"},
		MaxEffort: "medium", LeadEffort: "medium", CheapModel: "codex:economy",
	}
	next, _ := initialPlan()
	next.Parts = next.Parts[:1]
	if err := validatePlanCost(&next, profile); err == nil || !strings.Contains(err.Error(), "explicit model and effort") {
		t.Fatalf("accepted a new plan without cost allocation: %v", err)
	}
	high, low, regular, unlisted := "high", "low", "claude:regular", "codex:unlisted"
	next.Parts[0].Effort, next.Parts[0].Model = &high, &regular
	if err := validatePlanCost(&next, profile); err == nil || !strings.Contains(err.Error(), "profile cap medium") {
		t.Fatalf("allowed high effort in medium profile: %v", err)
	}
	next.Parts[0].Effort, next.Parts[0].Model = &low, &unlisted
	if err := validatePlanCost(&next, profile); err == nil || !strings.Contains(err.Error(), "outside the profile") {
		t.Fatalf("allowed an unlisted model: %v", err)
	}
	catalog := []store.ProviderStatus{
		{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "economy", Efforts: []string{"low"}}}},
		{Provider: "claude", Installed: true, Models: []store.ProviderModel{{ID: "regular", Efforts: []string{"medium"}}}},
	}
	next.Parts[0].Model = &regular
	if err := validatePlanCost(&next, profile, catalog); err == nil || !strings.Contains(err.Error(), "does not support low") {
		t.Fatalf("accepted unsupported effort: %v", err)
	}
	next.Parts[0].Effort = nil
	profile.LeadModel = regular
	part, err := legacyPartCost(next.Parts[0], profile, catalog)
	if err != nil || part.Model == nil || *part.Model != regular || part.Effort == nil || *part.Effort != "medium" {
		t.Fatalf("legacy assignment did not preserve the saved model: %+v, %v", part, err)
	}
	next.Parts[0].Narrow, next.Parts[0].Model = true, &regular
	if err := validatePlanCost(&next, profile); err == nil || !strings.Contains(err.Error(), "small-edit model") {
		t.Fatalf("allowed a non-economy narrow model: %v", err)
	}
	next.Parts[0].Model = nil
	if err := validatePlanCost(&next, profile); err != nil {
		t.Fatalf("narrow model should inherit designated economy choice: %v", err)
	}
}
