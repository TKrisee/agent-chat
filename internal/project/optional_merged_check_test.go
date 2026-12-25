package project

import (
	"slices"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/store"
)

// The one sink part's own run is the delivery's proof; several sinks leave
// the delivery without a combined check.
func TestDeliveryProofIsTheIntegrationPartsCheck(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	receipt := func(id string) partReceipt {
		return partReceipt{ID: id, Check: checks.Result{Command: "check " + id, Passed: true}}
	}
	state.Completed = map[string]partReceipt{"p-main": receipt("p-main"), "p-tests": receipt("p-tests")}
	if err := engine.prepareDelivery(t.Context(), state); err != nil || state.Delivery.Check != nil {
		t.Fatalf("several sinks claimed a combined check: %+v %v", state.Delivery.Check, err)
	}
	state.Plan.Parts[1].Dependencies = []string{"p-main"}
	if err := engine.prepareDelivery(t.Context(), state); err != nil || state.Delivery.Check == nil || state.Delivery.Check.Command != "check p-tests" {
		t.Fatalf("the integration part's check is not the proof: %+v %v", state.Delivery.Check, err)
	}
}

func TestDeliveryWithoutIntegrationPartSaysMergedCheckSkipped(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	state.Delivery.Check = nil
	state.Delivery.Review.Review.Launch = &store.LaunchSpec{Kind: "open", Path: "index.html"}
	if err := engine.deliver(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	target, err := engine.cfg.Store.ProjectLaunchTarget(t.Context(), state.ProjectID)
	if err != nil || !target.MergedCheckSkipped || target.Spec == nil {
		t.Fatalf("manual launch projection: %+v %v", target, err)
	}
	messages, err := engine.cfg.Store.FilterMessages(t.Context(), state.ChannelID, "", false, 0, 10)
	if err != nil || !slices.ContainsFunc(messages, func(m store.Message) bool {
		return m.Card != nil && m.Card.DeliveryCard != nil && m.Card.DeliveryCard.Check == nil
	}) {
		t.Fatalf("the delivery claimed a check: %v", err)
	}
}
