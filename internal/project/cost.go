package project

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/store"
)

func (e *Engine) costFor(ctx context.Context, projectID string) (*costprofile.Policy, error) {
	if e.cfg.CostPolicy == nil {
		return nil, nil
	}
	policy, err := e.cfg.CostPolicy(ctx, projectID)
	return &policy, err
}

// costGuidance tells a planning turn which models it may give the parts, and
// how much usage their providers have left.
func (e *Engine) costGuidance(ctx context.Context, policy *costprofile.Policy, seed string) string {
	if policy == nil {
		return ""
	}
	var usage []store.ProviderUsage
	if e.cfg.CostUsage != nil {
		usage = e.cfg.CostUsage(ctx)
	}
	return planCostGuidance(policy, usage, seed)
}

func planCostGuidance(policy *costprofile.Policy, usage []store.ProviderUsage, seed string) string {
	var prompt strings.Builder
	prompt.WriteString("\nAllowed worker models with their efforts. The order carries no preference.")
	var providers []string
	for _, model := range costprofile.Neutral(seed, policy.Models) {
		efforts := policy.Supported(model)
		if len(efforts) == 0 {
			continue
		}
		fmt.Fprintf(&prompt, "\n- %s: %s", model, strings.Join(efforts, ", "))
		if provider, _ := modelChoice(model); !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	if policy.CheapModel == "" {
		prompt.WriteString("\nNarrow work is unavailable in this profile.")
	} else {
		prompt.WriteString("\nNarrow work uses the profile's small-edit model at low. Leave its model and effort null.")
	}
	prompt.WriteString(" Give each normal work part a supported model and effort. Choose the model that fits the task first, treating providers equally. Use only the effort the work warrants. Remaining usage and reset times are additional context for similarly suitable choices. An eligible alternative may be worth considering when a comparably suitable provider has little known headroom, even if the alternative has no fresh observation. Unknown usage does not imply available capacity. Keep explicit operator choices within the profile, role limits and reserves. Every worker can draw pictures with code. Only Codex generates them; other workers can ask it to with make_picture. Where most of a part is art that is best generated, image true gives the part to Codex: then narrow is false, and model and effort are null. Lead and intake never edit files.")
	prompt.WriteString("\nRemaining usage of the workers' providers:")
	for _, provider := range providers {
		index := slices.IndexFunc(usage, func(item store.ProviderUsage) bool { return item.Provider == provider })
		if index < 0 || !usage[index].Fresh || len(usage[index].Windows) == 0 {
			fmt.Fprintf(&prompt, "\n- %s: unknown.", provider)
			continue
		}
		fmt.Fprintf(&prompt, "\n- %s:", provider)
		for _, window := range usage[index].Windows {
			fmt.Fprintf(&prompt, " %s %.6g%% remaining", window.Name, 100-window.UsedPct)
			if resets, err := time.Parse(time.RFC3339, window.ResetsAt); err == nil {
				prompt.WriteString(" (resets " + localTime(resets) + ")")
			}
			prompt.WriteString(";")
		}
		fmt.Fprintf(&prompt, " no new workers at %d%% or less.", usage[index].ReservePct)
	}
	return prompt.String()
}

// validatePlanCost holds a plan's new parts to the cost profile. The app
// chooses the model of narrow and image parts itself.
func validatePlanCost(next *plan, policy *costprofile.Policy) error {
	if next == nil || policy == nil {
		return nil
	}
	for _, part := range next.Parts {
		if part.Image || slices.Contains(next.Changes.Keep, part.ID) {
			continue
		}
		if part.Narrow {
			if policy.CheapModel == "" {
				return fmt.Errorf("part %s can't be narrow: the cost profile has no small-edit model", part.ID)
			}
			continue
		}
		if part.Model == nil || part.Effort == nil {
			return fmt.Errorf("part %s needs a model and effort from the cost profile", part.ID)
		}
		if err := policy.Check(*part.Model, *part.Effort); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
	}
	return nil
}
