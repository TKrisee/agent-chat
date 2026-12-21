package main

import (
	"context"
	"testing"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestCorrectionRoutingUsesLowEffortOnConfiguredLead(t *testing.T) {
	catalog := []store.ProviderStatus{{Provider: "claude", Installed: true, Models: claudeCostModels()}}
	profile := store.CostProfile{Models: []string{"claude:sonnet"}, MaxEffort: "xhigh", LeadEffort: "high", LeadModel: "claude:sonnet"}
	request := runner.SessionOptions{Role: "routing", NoTools: true}
	got, err := chooseCostModel(request, profile, "all_in", catalog)
	if err != nil || got.Provider != "claude" || got.Model != "sonnet" || got.Effort != "low" {
		t.Fatalf("route did not preserve the configured lead at low effort: %+v %v", got, err)
	}
	request.NoTools = false
	if _, err := chooseCostModel(request, profile, "all_in", catalog); err == nil {
		t.Fatal("routing with tools enabled was accepted")
	}
}

func TestCostProfileLearningAndNarrowStayLow(t *testing.T) {
	catalog := []store.ProviderStatus{{Provider: "claude", Installed: true, Models: claudeCostModels()}}
	profile := store.CostProfile{Models: []string{"claude:sonnet", "claude:haiku"}, LeadModel: "claude:sonnet", LeadEffort: "high", MaxEffort: "high"}
	request := runner.SessionOptions{Role: "learning", Provider: "codex", Model: "old-default", Effort: "high"}
	got, err := chooseCostModel(request, profile, "balanced", catalog)
	if err != nil || got.Provider != "claude" || got.Model != "sonnet" || got.Effort != "low" {
		t.Fatalf("learning fallback = %+v, %v", got, err)
	}
	if _, err := chooseCostModel(runner.SessionOptions{Role: "worker", Narrow: true}, profile, "balanced", catalog); err == nil {
		t.Fatal("narrow work substituted the lead when no cheap model was set")
	}
	profile.CheapModel = "claude:haiku"
	got, err = chooseCostModel(request, profile, "balanced", catalog)
	if err != nil || got.Model != "haiku" || got.Effort != "low" {
		t.Fatalf("learning cheap choice = %+v, %v", got, err)
	}
	profile.CheapModel = "claude:unavailable"
	if _, err := chooseCostModel(request, profile, "balanced", catalog); err == nil {
		t.Fatal("unavailable explicit cheap choice was ignored")
	}
}

func TestCostProfileWorkerLimitFallbackUsesAllowedOtherProvider(t *testing.T) {
	catalog := []store.ProviderStatus{
		{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "fixture", Efforts: []string{"medium", "high"}}}},
		{Provider: "claude", Installed: true, Models: claudeCostModels()},
	}
	profile := store.CostProfile{Models: []string{"codex:fixture", "claude:sonnet"}, LeadModel: "codex:fixture", LeadEffort: "high", MaxEffort: "high"}
	settings := store.Settings{SwitchWorkersOnLimit: true, ReservePct: store.ProviderReserves{Codex: 5, Claude: 10}}
	request := runner.SessionOptions{Role: "worker", Provider: "codex", Model: "fixture", Effort: "medium"}
	opts, err := applyCostAvailability(t.Context(), request, settings, profile, "balanced", catalog,
		func(_ context.Context, provider string, _ runner.SessionOptions, reserve int) error {
			if provider == "codex" {
				return runner.ErrProviderReserve
			}
			if provider != "claude" || reserve != 10 {
				t.Fatal("fallback skipped alternate provider's own reserve")
			}
			return nil
		})
	if err != nil || opts.Provider != "claude" || opts.Model != "sonnet" || opts.Effort != "medium" {
		t.Fatalf("worker fallback did not preserve the profile: %+v %v", opts, err)
	}
	if _, err := applyCostAvailability(t.Context(), request, settings, profile, "balanced", catalog,
		func(_ context.Context, provider string, _ runner.SessionOptions, _ int) error {
			if provider != "codex" {
				t.Fatal("fallback bypassed non-limit error")
			}
			return runner.ErrProviderUnavailable
		}); err == nil {
		t.Fatal("generic unavailability did not hold")
	}
}

func TestConsultRoutingPreservesAuthorizedChoice(t *testing.T) {
	catalog := []store.ProviderStatus{
		{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "lead", Efforts: []string{"low", "medium", "high"}}}},
		{Provider: "claude", Installed: true, Models: claudeCostModels()},
	}
	profile := store.CostProfile{
		Models: []string{"codex:lead", "claude:haiku", "claude:sonnet"}, MaxEffort: "high",
		LeadModel: "codex:lead", LeadEffort: "medium", CheapModel: "claude:haiku",
	}
	consult := runner.SessionOptions{Role: "consult", Provider: "claude", Model: "haiku", Effort: "low", NoTools: true}
	review := runner.SessionOptions{Role: "consult", Provider: "claude", Model: "sonnet", Effort: "medium", NoTools: true, AvoidProvider: "codex"}
	for _, request := range []runner.SessionOptions{consult, review} {
		got, err := chooseCostModel(request, profile, "balanced", catalog)
		if err != nil || got.Provider != request.Provider || got.Model != request.Model || got.Effort != request.Effort {
			t.Fatalf("consultation selection changed: %+v %v", got, err)
		}
		calls := 0
		settings := store.Settings{SwitchWorkersOnLimit: true, ReservePct: store.ProviderReserves{Claude: 5}}
		_, err = applyCostAvailability(t.Context(), got, settings, profile, "balanced", catalog,
			func(_ context.Context, provider string, _ runner.SessionOptions, reserve int) error {
				calls++
				if provider != request.Provider || reserve != 5 {
					t.Fatalf("wrong consultation reserve candidate %s, %d", provider, reserve)
				}
				return runner.ErrProviderReserve
			})
		if err != runner.ErrProviderReserve || calls != 1 {
			t.Fatalf("consultation hold changed or tried a fallback: %v, %d", err, calls)
		}
	}
	for name, modify := range map[string]func(*runner.SessionOptions){
		"same provider":   func(s *runner.SessionOptions) { s.AvoidProvider = s.Provider },
		"above lead cap":  func(s *runner.SessionOptions) { s.Effort = "high" },
		"unlisted model":  func(s *runner.SessionOptions) { s.Model = "unlisted" },
		"web enabled":     func(s *runner.SessionOptions) { s.AllowWeb = true },
		"tools enabled":   func(s *runner.SessionOptions) { s.NoTools = false },
		"extra read root": func(s *runner.SessionOptions) { s.ReadRoots = []string{"/tmp"} },
	} {
		t.Run(name, func(t *testing.T) {
			request := review
			modify(&request)
			if _, err := chooseCostModel(request, profile, "balanced", catalog); err == nil {
				t.Fatal("unsafe review allowed")
			}
		})
	}
}
