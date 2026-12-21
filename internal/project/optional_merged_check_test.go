package project

import (
	"encoding/json"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestOptionalMergedCheckContract(t *testing.T) {
	p, target := initialPlan()
	p.Check = checkSpec{}
	p.MergedCheckSkipped = true
	if err := validatePlan(p, nil, target); err != nil {
		t.Fatalf("optional check rejected: %v", err)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip plan
	if err := json.Unmarshal(data, &roundtrip); err != nil || !roundtrip.MergedCheckSkipped || roundtrip.Check != (checkSpec{}) {
		t.Fatalf("null check roundtrip: %+v %v", roundtrip.Check, err)
	}
	var legacy plan
	if err := json.Unmarshal([]byte(`{"revision":1}`), &legacy); err != nil || legacy.MergedCheckSkipped {
		t.Fatal("omitted legacy choice treated as skip")
	}
	legacyJSON, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(legacyJSON, &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields["milestone_check"]; present {
		t.Fatal("missing legacy choice serialized as explicit skip")
	}
	p.MergedCheckSkipped = false
	p.Check = checkSpec{Command: " ", Timeout: 30}
	if err := validatePlan(p, nil, target); err == nil {
		t.Fatal("invalid non-null check accepted")
	}
}

func TestNoMergedCheckCannotAcceptMissingWorkerProof(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	part := state.Plan.Parts[0]
	other := part
	other.ID = "p-other"
	state.Plan.Parts = []partSpec{part, other}
	state.Plan.Check = checkSpec{}
	state.Plan.MergedCheckSkipped = true
	state.Completed = map[string]partReceipt{}
	state.Delivery.NoMergedCheck = true
	state.Delivery.WorkerProof = nil
	if err := engine.publish(t.Context(), state); err == nil {
		t.Fatal("accepted missing worker proof")
	}
	if receipt := deliveryReceipt(engine, state.Delivery); receipt != nil {
		t.Fatal("fabricated merged check")
	}
}

func TestNoMergedCheckPublishesWithAllWorkerProofAndManualLaunch(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	part := state.Plan.Parts[0]
	other := part
	other.ID = "p-other"
	state.Plan.Parts = []partSpec{part, other}
	state.Plan.Check = checkSpec{}
	state.Plan.MergedCheckSkipped = true
	candidate := state.Delivery.Candidate
	exit := 0
	receipt := partReceipt{AttemptHead: candidate.Tip, WorkerObservedProof: true,
		Integration: workspace.Integration{Commit: candidate.Tip},
		Check:       checks.Result{TreeID: candidate.Tip, Command: part.Check.Command, Passed: true, ExitCode: &exit}}
	state.Completed = map[string]partReceipt{part.ID: receipt, other.ID: receipt}
	state.Delivery.NoMergedCheck = true
	state.Delivery.Check = checks.Result{}
	state.Delivery.Review.Review.Launch = &store.LaunchSpec{Kind: "open", Path: "index.html"}
	if err := engine.publish(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	target, err := engine.cfg.Store.ProjectLaunchTarget(t.Context(), state.RequesterID, state.ProjectID)
	if err != nil || !target.MergedCheckSkipped || target.Spec == nil || target.Commit != candidate.Candidate {
		t.Fatalf("manual launch projection: %+v %v", target, err)
	}
}
