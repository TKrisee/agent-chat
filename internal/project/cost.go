package project

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

var effortOrder = []string{"low", "medium", "high", "xhigh"}

func (e *Engine) costFor(ctx context.Context, projectID string) (*store.CostProfile, error) {
	if e.cfg.CostPolicy == nil {
		return nil, nil
	}
	policy, err := e.cfg.CostPolicy(ctx, projectID)
	return &policy, err
}

func costGuidance(policy *store.CostProfile, catalogs ...[]store.ProviderStatus) string {
	if policy == nil {
		return ""
	}
	choices := policy.Models
	if len(catalogs) > 0 && catalogs[0] != nil {
		choices = nil
		for _, model := range policy.Models {
			allowed := supportedEfforts(model, policy, catalogs[0])
			if len(allowed) > 0 {
				choices = append(choices, model+" ("+strings.Join(allowed, ", ")+")")
			}
		}
	}
	return fmt.Sprintf("\nAllowed worker models and supported efforts: [%s]. Max effort: %s. Small-edit worker: %s at low. Give every non-narrow part an explicit model and effort. Choose a lower-cost low-effort pair for mechanical work, a moderate pair for ordinary work, and stronger pairs only when justified. Narrow uses the configured cheap model at low. For a part requiring the native image tool, set image true, narrow false, and leave model and effort null for Codex selection within this profile. Lead and intake never edit files or generate images.",
		strings.Join(choices, ", "), policy.MaxEffort, policy.CheapModel)
}

func validatePlanCost(next *plan, policy *store.CostProfile, catalogs ...[]store.ProviderStatus) error {
	if next == nil {
		return nil
	}
	for i, part := range next.Parts {
		if part.Image && !part.Narrow && part.Model == nil && part.Effort == nil {
			continue // The worker router selects an allowed Codex model and effort.
		}
		if part.Image {
			return fmt.Errorf("plan.parts[%d] (%s): use normal review for a project image part and leave model and effort null for profile-based Codex selection", i, part.ID)
		}
		if policy != nil && !part.Narrow && (part.Model == nil || part.Effort == nil) {
			return fmt.Errorf("plan.parts[%d] (%s) requires an explicit model and effort from this cost profile", i, part.ID)
		}
		if policy != nil && part.Narrow && policy.CheapModel == "" {
			return fmt.Errorf("plan.parts[%d] cannot use narrow execution without a configured eligible small-edit model", i)
		}
		if part.Effort != nil {
			level := slices.Index(effortOrder, *part.Effort)
			if level < 0 {
				return fmt.Errorf("plan.parts[%d].effort for %s must be low, medium, high, xhigh, or null", i, part.ID)
			}
			if part.Narrow && *part.Effort != "low" {
				return fmt.Errorf("plan.parts[%d].effort for narrow part %s must be low or null", i, part.ID)
			}
			if policy != nil && level > slices.Index(effortOrder, policy.MaxEffort) {
				return fmt.Errorf("plan.parts[%d].effort for %s exceeds profile cap %s; choose an allowed effort", i, part.ID, policy.MaxEffort)
			}
		}
		if policy != nil && part.Model != nil {
			if !slices.Contains(policy.Models, *part.Model) {
				return fmt.Errorf("plan.parts[%d].model for %s is outside the profile; choose an allowed model", i, part.ID)
			}
			if part.Narrow && *part.Model != policy.CheapModel {
				return fmt.Errorf("plan.parts[%d].model for narrow part %s must be the configured small-edit model or null", i, part.ID)
			}
		}
		if policy != nil && len(catalogs) > 0 && catalogs[0] != nil {
			model, effort := policy.CheapModel, "low"
			if !part.Narrow {
				model, effort = *part.Model, *part.Effort
			}
			if !slices.Contains(supportedEfforts(model, policy, catalogs[0]), effort) {
				return fmt.Errorf("plan.parts[%d] (%s): %s does not support %s effort in this cost profile; choose a supported pair or check the cost profile in Settings", i, part.ID, model, effort)
			}
		}
	}
	return nil
}

func (e *Engine) costCatalog() []store.ProviderStatus {
	if e.cfg.CostCatalog == nil {
		return nil
	}
	return e.cfg.CostCatalog()
}

func supportedEfforts(model string, policy *store.CostProfile, catalog []store.ProviderStatus) []string {
	provider, id := modelChoice(model)
	if !slices.Contains(policy.Models, model) {
		return nil
	}
	var result []string
	for _, status := range catalog {
		if status.Provider != provider || !status.Installed {
			continue
		}
		for _, entry := range status.Models {
			if entry.ID != id {
				continue
			}
			for _, effort := range effortOrder[:slices.Index(effortOrder, policy.MaxEffort)+1] {
				if slices.Contains(entry.Efforts, effort) {
					result = append(result, effort)
				}
			}
			return result
		}
	}
	return nil
}

// Fill only missing settings from old queued plans; never rewrite a recorded choice.
func legacyPartCost(part partSpec, policy *store.CostProfile, catalog []store.ProviderStatus) (partSpec, error) {
	if policy == nil || part.Narrow || part.Image || (part.Model != nil && part.Effort != nil) {
		return part, nil
	}
	models := append([]string{policy.LeadModel}, policy.Models...)
	if part.Model != nil {
		models = []string{*part.Model}
	}
	for _, model := range models {
		allowed := supportedEfforts(model, policy, catalog)
		if len(allowed) == 0 {
			continue
		}
		effort := "medium"
		if !slices.Contains(allowed, effort) {
			effort = allowed[0]
		}
		if part.Effort != nil {
			effort = *part.Effort
			if !slices.Contains(allowed, effort) {
				continue
			}
		}
		part.Model, part.Effort = &model, &effort
		return part, nil
	}
	return part, fmt.Errorf("could not choose a supported model and effort for queued part %s; check the cost profile in Settings", part.ID)
}
