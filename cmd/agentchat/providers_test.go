package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestProviderReserveUsesCredibleWindowData(t *testing.T) {
	codex, blocked := codexWindows([]byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"primary":{"usedPercent":81,"resetsAt":1760000000},"secondary":{"usedPercent":101}}}`))
	if blocked || len(codex) != 1 || codex[0].UsedPct != 81 || codex[0].ResetsAt == "" || !providerAtReserve(codex, 20) {
		t.Fatalf("unexpected Codex windows: %+v, blocked=%t", codex, blocked)
	}
	if recentProviderWindow(time.Now().Add(time.Hour)) || !recentProviderWindow(time.Now()) {
		t.Fatal("incorrect provider window freshness handling")
	}
}

func TestClaudeAllowanceReceiptBindsAccountAndKeepsIndependentWindows(t *testing.T) {
	dir := t.TempDir()
	meter := openClaudeMeter(dir)
	meter.setBinding("test-account-one")
	now := time.Now()
	used := 82.0
	for _, bucket := range []string{"five_hour", "seven_day", "seven_day_sonnet", "unknown"} {
		meter.remember(meterReceipt{Bucket: bucket, At: now, Reset: now.Add(time.Hour), UsedPct: &used})
	}
	loaded := openClaudeMeter(dir)
	loaded.setBinding("test-account-one")
	observed := claudeObservation(providerObservation{}, loaded.restore(now.Add(time.Minute)), now.Add(time.Minute))
	if len(observed.windows) != 2 || !providerAtReserve(observed.windows, 20) {
		t.Fatalf("both matching recent account windows were not restored: %+v", observed.windows)
	}
	later := now.Add(providerWindowFreshness + time.Second)
	stale := claudeObservation(providerObservation{}, loaded.restore(later), later)
	if len(stale.displayWindows) != 2 || len(stale.windows) != 0 || stale.blocked || !stale.displayAt.Equal(now) {
		t.Fatalf("retained receipt did not remain visible only: %+v", stale)
	}
	for _, window := range stale.displayWindows {
		if window.Fresh == nil || *window.Fresh || window.ObservedAt != now.UTC().Format(time.RFC3339) {
			t.Fatalf("stale window lost its observation timestamp: %+v", window)
		}
	}
	if receipts := loaded.restore(now.Add(time.Hour)); len(receipts) != 0 {
		t.Fatal("expired reset was restored")
	}
	loaded.setBinding("test-account-two")
	if receipts := loaded.restore(now.Add(time.Minute)); len(receipts) != 0 {
		t.Fatal("different account received an earlier meter")
	}
	if loaded.acceptsLive(now) {
		t.Fatal("old session notification survived the account change")
	}
}

func TestClaudeReserveAndHardBlockUseAccountScopeAndFreshReset(t *testing.T) {
	now := time.Now()
	event := func(status, bucket string, utilization float64, resets time.Time) meterReceipt {
		return decodeClaudeMeter(runner.ClaudeRateObservation{ObservedAt: now, RateLimits: []byte(fmt.Sprintf(
			`{"status":%q,"rateLimitType":%q,"utilization":%g,"resetsAt":%d}`, status, bucket, utilization, resets.Unix()))})
	}
	next := now.Add(time.Hour)
	scoped := event("rejected", "seven_day_sonnet", 1, next)
	unknown := event("blocked", "unrecognized", 1, next)
	five := event("allowed_warning", "five_hour", .83, next)
	seven := event("allowed", "seven_day", .25, next)
	obs := claudeObservation(providerObservation{}, []meterReceipt{five, seven, scoped, unknown}, now)
	if obs.blocked || len(obs.windows) != 2 || obs.windows[0].UsedPct != 83 ||
		!providerAtReserve(obs.windows, 20) || providerAtReserve(obs.windows, 5) {
		t.Fatalf("expected 83%% to hold at 20%% reserve only: %+v", obs)
	}
	expired := event("rejected", "five_hour", 1, now.Add(-time.Minute))
	noReset := event("allowed_warning", "seven_day", .99, time.Time{})
	obs = claudeObservation(providerObservation{}, []meterReceipt{expired, noReset, scoped, unknown}, now)
	if obs.blocked || len(obs.windows) != 0 {
		t.Fatalf("expired, absent reset or scoped observations affected account eligibility: %+v", obs)
	}
	for _, status := range []string{"blocked", "rejected"} {
		hard := event(status, "five_hour", .1, time.Time{})
		obs = claudeObservation(providerObservation{}, []meterReceipt{hard}, now)
		if !obs.blocked || !obs.hardResetUnknown || len(obs.windows) != 0 {
			t.Fatalf("account-wide %s without a reset was not classified as a hard block: %+v", status, obs)
		}
	}
	stale := five
	stale.At = now.Add(-providerWindowFreshness - time.Second)
	obs = claudeObservation(providerObservation{}, []meterReceipt{stale, seven}, now)
	if len(obs.windows) != 1 || providerAtReserve(obs.windows, 20) {
		t.Fatalf("stale high window counted because another window is fresh: %+v", obs.windows)
	}
	if len(obs.displayWindows) != 2 || obs.displayWindows[0].Fresh == nil || *obs.displayWindows[0].Fresh ||
		obs.displayWindows[1].Fresh == nil || !*obs.displayWindows[1].Fresh {
		t.Fatalf("mixed freshness was not retained: %+v", obs.displayWindows)
	}
}

func TestWorkerProviderSelectionAppliesCandidateReserve(t *testing.T) {
	windows := []store.UsageWindow{{UsedPct: 83}}
	usable := func(_ context.Context, provider string, opts runner.SessionOptions, reserve int) error {
		if opts.Role == "worker" && providerAtReserve(windows, reserve) {
			return &providerHold{provider: provider, cause: runner.ErrProviderReserve, reserve: reserve}
		}
		return nil
	}
	for _, tc := range []struct {
		name, requested, role, want string
		reserves                    store.ProviderReserves
		wantHold                    bool
	}{
		{"Codex to Claude", "codex", "worker", "claude", store.ProviderReserves{Codex: 20, Claude: 5}, false},
		{"Claude to Codex", "claude", "worker", "codex", store.ProviderReserves{Codex: 5, Claude: 20}, false},
		{"Claude under own cutoff", "claude", "worker", "claude", store.ProviderReserves{Codex: 20, Claude: 5}, false},
		{"both at reserve", "codex", "worker", "codex", store.ProviderReserves{Codex: 20, Claude: 20}, true},
		{"lead stays on Claude", "claude", "lead", "claude", store.ProviderReserves{Codex: 5, Claude: 20}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := store.Settings{ReservePct: tc.reserves, SwitchWorkersOnLimit: true}
			catalog := []store.ProviderStatus{
				{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "gpt-6.1-terra", Efforts: []string{"low"}}}},
				{Provider: "claude", Installed: true, Models: []store.ProviderModel{{ID: "haiku", Efforts: []string{"low"}}}},
			}
			profile := store.CostProfile{
				Models:    []string{"codex:gpt-6.1-terra", "claude:haiku"},
				MaxEffort: "low", LeadModel: "claude:haiku", LeadEffort: "low",
			}
			model := "gpt-6.1-terra"
			if tc.requested == "claude" {
				model = "haiku"
			}
			opts, err := applyCostAvailability(t.Context(), runner.SessionOptions{Provider: tc.requested, Role: tc.role, Model: model, Effort: "low"}, settings, profile, "balanced", catalog, usable)
			if opts.Provider != tc.want {
				t.Fatalf("provider = %q, want %q", opts.Provider, tc.want)
			}
			if tc.wantHold {
				var hold *providerHold
				if !errors.As(err, &hold) || !errors.Is(err, runner.ErrProviderReserve) || hold.provider != tc.requested {
					t.Fatalf("expected requested provider's reserve hold, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCodexUsageNamesUseNativeDuration(t *testing.T) {
	windows, _ := codexWindows([]byte(`{"rateLimits":{"primary":{"usedPercent":27,"windowDurationMins":300},"secondary":{"usedPercent":12,"windowDurationMins":10080}}}`))
	if len(windows) != 2 || windows[0].Name != "5 h" || windows[1].Name != "week" {
		t.Fatalf("duration labels = %+v", windows)
	}
	windows, _ = codexWindows([]byte(`{"rateLimits":{"primary":{"usedPercent":27,"windowDurationMins":120},"secondary":{"usedPercent":12}}}`))
	if len(windows) != 2 || windows[0].Name != "2 h" || windows[1].Name != "Secondary" {
		t.Fatalf("duration and fallback labels = %+v", windows)
	}
}

func TestCostProfileDispatchRejectsUnlistedAndUnsupportedChoices(t *testing.T) {
	catalog := []store.ProviderStatus{
		{Provider: "codex", Installed: true, Models: []store.ProviderModel{
			{ID: "default-model", IsDefault: true, Efforts: []string{"low", "medium", "high"}},
			{ID: "gpt-6.1-terra", Efforts: []string{"low", "medium"}},
			{ID: "premium-model", Efforts: []string{"low", "medium", "high", "xhigh"}},
		}},
		{Provider: "claude", Installed: true, Models: claudeCostModels()},
	}
	profile := store.CostProfile{Models: []string{"codex:gpt-6.1-terra", "claude:haiku", "claude:sonnet"},
		LeadModel: "claude:sonnet", CheapModel: "codex:gpt-6.1-terra", LeadEffort: "medium", MaxEffort: "medium"}
	got, err := chooseCostModel(runner.SessionOptions{Role: "worker", Narrow: true, Provider: "codex", Model: "premium-model",
		Effort: "xhigh", EffortExplicit: true}, profile, "budget", catalog)
	if err != nil || got.Provider != "codex" || got.Model != "gpt-6.1-terra" || got.Effort != "low" {
		t.Fatalf("small work did not choose low economy: %+v %v", got, err)
	}
	for _, request := range []runner.SessionOptions{
		{Role: "worker", Provider: "codex", Model: "premium-model"},
		{Role: "worker", Provider: "claude", Model: "haiku", Effort: "high", EffortExplicit: true},
		{Role: "worker", Provider: "claude", Model: "haiku"},
		{Role: "worker", Effort: "low"},
		{Role: "lead", WritableRoot: "/private/tmp/unsafe"},
	} {
		if _, err := chooseCostModel(request, profile, "budget", catalog); err == nil {
			t.Fatalf("unauthorized choice accepted: %+v", request)
		}
	}
	got, err = chooseCostModel(runner.SessionOptions{Role: "lead", ReplyOnly: true}, profile, "budget", catalog)
	if err != nil || got.Provider != "claude" || got.Model != "sonnet" || got.Effort != "low" {
		t.Fatalf("budget reply did not preserve lead provider and lower effort: %+v %v", got, err)
	}
}

func TestIntakeEffortCapPreservesProfileAndLead(t *testing.T) {
	catalog := []store.ProviderStatus{{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "test-model", Efforts: []string{"low", "medium", "high"}}}}}
	for _, tc := range []struct{ role, lead, cap, want string }{
		{"intake", "high", "high", "medium"},
		{"intake", "low", "high", "low"},
		{"intake", "high", "low", "low"},
		{"lead", "high", "high", "high"},
	} {
		t.Run(tc.role+"-"+tc.lead+"-"+tc.cap, func(t *testing.T) {
			profile := store.CostProfile{Models: []string{"codex:test-model"}, LeadModel: "codex:test-model", LeadEffort: tc.lead, MaxEffort: tc.cap}
			got, err := chooseCostModel(runner.SessionOptions{Role: tc.role}, profile, "balanced", catalog)
			if err != nil || got.Effort != tc.want {
				t.Fatalf("effort = %q, want %q; error = %v", got.Effort, tc.want, err)
			}
		})
	}
}
