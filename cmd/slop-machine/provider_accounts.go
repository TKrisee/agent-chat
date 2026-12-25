package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

func signInState(signedIn bool) string {
	if signedIn {
		return "signed_in"
	}
	return "signed_out"
}

// readClaude reads Claude Code's answers to initialize and get_usage.
func readClaude(ctx context.Context, claude *runner.Claude, a *account) {
	account, usage := claude.Account(ctx)
	var about struct {
		Models []struct {
			Value, ResolvedModel, DisplayName string
			SupportedEffortLevels             []string
		}
		Account struct{ TokenSource, APIKeySource string }
	}
	if json.Unmarshal(account, &about) == nil {
		a.status.SignInState = signInState(about.Account.TokenSource != "none" || about.Account.APIKeySource != "")
		a.status.Models = nil
		for _, model := range about.Models {
			// The names that always mean the newest model of a line. The list
			// also has every older version, under its full name.
			if model.Value != "default" && model.Value != model.ResolvedModel {
				a.status.Models = append(a.status.Models, store.ProviderModel{ID: model.Value, Label: model.DisplayName, Efforts: model.SupportedEffortLevels})
			}
		}
	}
	type window struct {
		Utilization float64
		ResetsAt    string `json:"resets_at"`
	}
	var reply struct {
		RateLimits *struct {
			FiveHour   *window `json:"five_hour"`
			SevenDay   *window `json:"seven_day"`
			ExtraUsage struct {
				IsEnabled bool `json:"is_enabled"`
			} `json:"extra_usage"`
			Breakdown struct {
				AsOf time.Time `json:"as_of"`
			} `json:"seven_day_breakdown"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(usage, &reply) != nil || reply.RateLimits == nil {
		return
	}
	limits := reply.RateLimits
	a.windows = nil
	for i, w := range []*window{limits.FiveHour, limits.SevenDay} {
		if w != nil {
			a.windows = append(a.windows, store.UsageWindow{Name: []string{"5 h", "week"}[i], UsedPct: w.Utilization, ResetsAt: w.ResetsAt})
		}
	}
	a.blocked = a.used() >= 100 && !limits.ExtraUsage.IsEnabled
	// Without a connection Claude Code repeats its last reading.
	if a.at = limits.Breakdown.AsOf; a.at.IsZero() {
		a.at = time.Now()
	}
}

// readCodex reads the app server's account, models and rate limits.
func readCodex(ctx context.Context, codex *runner.Codex, a *account) {
	if raw, err := codex.Account(ctx); err == nil {
		var reply struct {
			Account            *struct{}
			RequiresOpenAIAuth bool
		}
		// No account could also mean a provider that needs no sign-in.
		if json.Unmarshal(raw, &reply) == nil && (reply.Account != nil || reply.RequiresOpenAIAuth) {
			a.status.SignInState = signInState(reply.Account != nil)
		}
	}
	if pages, err := codex.Models(ctx); err == nil {
		a.status.Models = nil
		for _, raw := range pages {
			var page struct {
				Data []struct {
					Model, DisplayName        string
					IsDefault, Hidden         bool
					SupportedReasoningEfforts []struct{ ReasoningEffort string }
				}
			}
			if json.Unmarshal(raw, &page) != nil {
				continue
			}
			for _, model := range page.Data {
				if model.Hidden {
					continue
				}
				var efforts []string
				for _, option := range model.SupportedReasoningEfforts {
					efforts = append(efforts, option.ReasoningEffort)
				}
				a.status.Models = append(a.status.Models, store.ProviderModel{ID: model.Model, Label: model.DisplayName, IsDefault: model.IsDefault, Efforts: efforts})
			}
		}
	}
	type window struct {
		UsedPercent        float64
		ResetsAt           int64
		WindowDurationMins int
	}
	var reply struct {
		RateLimits           struct{ Primary, Secondary *window }
		OrdinaryUsageAllowed *bool
	}
	raw, err := codex.RateLimits(ctx)
	if err != nil || json.Unmarshal(raw, &reply) != nil {
		return
	}
	a.windows, a.at = nil, time.Now()
	for _, w := range []*window{reply.RateLimits.Primary, reply.RateLimits.Secondary} {
		if w == nil {
			continue
		}
		next := store.UsageWindow{Name: "week", UsedPct: w.UsedPercent}
		if w.WindowDurationMins != 7*24*60 {
			next.Name = fmt.Sprintf("%d h", w.WindowDurationMins/60)
		}
		if w.ResetsAt != 0 {
			next.ResetsAt = time.Unix(w.ResetsAt, 0).UTC().Format(time.RFC3339)
		}
		a.windows = append(a.windows, next)
	}
	a.blocked = reply.OrdinaryUsageAllowed != nil && !*reply.OrdinaryUsageAllowed
}
