package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

var effortLevels = []string{"low", "medium", "high", "xhigh"}

func effortRank(effort string) int { return slices.Index(effortLevels, effort) + 1 }

func claudeCostModels() []store.ProviderModel {
	// Stable CLI aliases, with a conservative set of documented model
	// capabilities. Availability still depends on the signed-in account.
	return []store.ProviderModel{
		{ID: "haiku", Label: "Haiku", Efforts: []string{"low", "medium"}, DefaultEffort: "medium"},
		{ID: "sonnet", Label: "Sonnet", IsDefault: true, Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		{ID: "opus", Label: "Opus", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium"},
		{ID: "fable", Label: "Fable", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium"},
	}
}

func (p *providerRuntime) costCatalog() []store.ProviderStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return []store.ProviderStatus{p.observed["codex"].status, p.observed["claude"].status}
}

func (p *providerRuntime) costPolicy(ctx context.Context, projectID string) (store.CostProfile, error) {
	settings, err := p.database.Settings(ctx, store.OperatorID)
	if err != nil {
		return store.CostProfile{}, err
	}
	_, profile, err := p.effectiveCost(ctx, projectID, settings, p.costCatalog())
	return profile, err
}

func (p *providerRuntime) effectiveCost(ctx context.Context, projectID string, settings store.Settings, catalog []store.ProviderStatus) (string, store.CostProfile, error) {
	key := settings.Profile
	if projectID != "" {
		var err error
		key, err = p.database.ProjectProfile(ctx, store.OperatorID, projectID)
		if err != nil {
			return "", store.CostProfile{}, err
		}
	}
	if key == "" {
		key = "balanced"
	}
	profile, ok := store.EffectiveProfiles(settings.Profiles, catalog)[key]
	if !ok {
		return "", store.CostProfile{}, fmt.Errorf("unknown cost profile %q", key)
	}
	return key, profile, nil
}

func (p *providerRuntime) resolveCostRoute(ctx context.Context, opts runner.SessionOptions, settings store.Settings) (runner.SessionOptions, error) {
	catalog := p.costCatalog()
	key, profile, err := p.effectiveCost(ctx, opts.ProjectID, settings, catalog)
	if err != nil {
		return opts, err
	}
	opts, err = chooseCostModel(opts, profile, key, catalog)
	if err != nil {
		return opts, err
	}
	return applyCostAvailability(ctx, opts, settings, profile, key, catalog, p.usable)
}

func applyCostAvailability(ctx context.Context, opts runner.SessionOptions, settings store.Settings,
	profile store.CostProfile, key string, catalog []store.ProviderStatus,
	usable func(context.Context, string, runner.SessionOptions, int) error,
) (runner.SessionOptions, error) {
	err := usable(ctx, opts.Provider, opts, settings.ReservePct.For(opts.Provider))
	if err == nil || opts.Role != "worker" || opts.Image || opts.Narrow || !settings.SwitchWorkersOnLimit ||
		(!errors.Is(err, runner.ErrProviderReserve) && !errors.Is(err, runner.ErrProviderBlocked) && opts.AvoidProvider != opts.Provider) {
		return opts, err
	}
	// Prefer a declared economy choice, then another model explicitly
	// allowed by this profile. A replacement never raises the effort.
	candidates := []string{profile.CheapModel}
	candidates = append(candidates, store.EconomyModels()...)
	candidates = append(candidates, profile.Models...)
	seen := map[string]bool{}
	for _, qualified := range candidates {
		provider, model, ok := strings.Cut(qualified, ":")
		if !ok || seen[qualified] || provider == opts.Provider || provider == opts.AvoidProvider {
			continue
		}
		seen[qualified] = true
		fallback := opts
		fallback.Provider, fallback.Model = provider, model
		selected := allowedModel(profile, catalog, provider, model)
		fallback.Effort = supportedEffort(selected, min(effortRank(opts.Effort), effortRank(profile.MaxEffort)))
		if fallback.Effort == "" {
			continue
		}
		picked, pickErr := chooseCostModel(fallback, profile, key, catalog)
		if pickErr == nil && usable(ctx, provider, picked, settings.ReservePct.For(provider)) == nil {
			return picked, nil
		}
	}
	return opts, err
}

func (p *providerRuntime) validateCostTurn(ctx context.Context, bound runner.SessionOptions) error {
	settings, err := p.database.Settings(ctx, store.OperatorID)
	if err != nil {
		return err
	}
	catalog := p.costCatalog()
	key, profile, err := p.effectiveCost(ctx, bound.ProjectID, settings, catalog)
	if err != nil {
		return err
	}
	picked, err := chooseCostModel(bound, profile, key, catalog)
	if err != nil {
		return errors.Join(runner.ErrChannelPolicyChanged, err)
	}
	if picked.Provider != bound.Provider || picked.Model != bound.Model || picked.Effort != bound.Effort {
		return runner.ErrChannelPolicyChanged
	}
	if bound.Role == "consult" {
		return p.usable(ctx, bound.Provider, bound, settings.ReservePct.For(bound.Provider))
	}
	return nil
}

func allowedModel(profile store.CostProfile, catalog []store.ProviderStatus, provider, id string) store.ProviderModel {
	if !slices.Contains(profile.Models, provider+":"+id) {
		return store.ProviderModel{}
	}
	for _, status := range catalog {
		if !status.Installed || status.Provider != provider {
			continue
		}
		for _, model := range status.Models {
			if model.ID == id {
				return model
			}
		}
	}
	return store.ProviderModel{}
}

func supportedEffort(model store.ProviderModel, ceiling int) string {
	for ; ceiling > 0; ceiling-- {
		if slices.Contains(model.Efforts, effortLevels[ceiling-1]) {
			return effortLevels[ceiling-1]
		}
	}
	return ""
}

func chooseCostModel(opts runner.SessionOptions, profile store.CostProfile, key string, catalog []store.ProviderStatus) (runner.SessionOptions, error) {
	switch opts.Role {
	case "worker":
		if opts.Image {
			if opts.WritableRoot == "" || opts.NoTools || opts.ReplyOnly || opts.AvoidProvider == "codex" {
				return opts, errors.New("image generation requires an available writable Codex worker")
			}
			opts.Provider, opts.Model, opts.Effort = "", "", ""
			candidates := append([]string{profile.CheapModel}, profile.Models...)
			for _, qualified := range candidates {
				provider, model, ok := strings.Cut(qualified, ":")
				if !ok || provider != "codex" {
					continue
				}
				selected := allowedModel(profile, catalog, provider, model)
				cap := effortRank(profile.MaxEffort)
				for _, effort := range effortLevels[:cap] {
					if slices.Contains(selected.Efforts, effort) {
						opts.Provider, opts.Model, opts.Effort = provider, model, effort
						break
					}
				}
				if opts.Model != "" {
					break
				}
			}
			if opts.Model == "" {
				return opts, fmt.Errorf("the %s profile has no available Codex model within its effort limit. Allow one in Settings to generate images", key)
			}
		} else if opts.Narrow {
			opts.Provider, opts.Model, _ = strings.Cut(profile.CheapModel, ":")
			opts.Effort = "low"
		}
	case "learning":
		qualified := profile.CheapModel
		if qualified == "" {
			qualified = profile.LeadModel
		}
		opts.Provider, opts.Model, _ = strings.Cut(qualified, ":")
		opts.Effort = "low"
	case "consult":
		if !opts.NoTools || opts.WritableRoot != "" || opts.MCPProxy != nil || opts.AllowWeb ||
			opts.AllowWorkerNetwork || len(opts.ReadRoots) != 0 || len(opts.SkillPaths) != 0 ||
			opts.UseHomeFolder || len(opts.WarmReadRoots) != 0 {
			return opts, fmt.Errorf("consultation requires a tool-free channel without filesystem grants")
		}
		if opts.AvoidProvider == "" && opts.Effort != "low" {
			return opts, fmt.Errorf("consultation requires low effort")
		}
		if opts.AvoidProvider != "" && (opts.Provider == opts.AvoidProvider || effortRank(opts.Effort) > effortRank(profile.LeadEffort)) {
			return opts, fmt.Errorf("independent review requires another provider within the lead effort cap")
		}
	case "lead", "intake", "routing":
		if opts.WritableRoot != "" {
			return opts, fmt.Errorf("lead, intake and routing turns must be read-only")
		}
		opts.Provider, opts.Model, _ = strings.Cut(profile.LeadModel, ":")
		opts.Effort = profile.LeadEffort
		if opts.Role == "routing" {
			if !opts.NoTools {
				return opts, fmt.Errorf("correction routing requires a tool-free channel")
			}
			opts.Effort = "low"
		} else if opts.ReplyOnly {
			opts.Effort = "medium"
			if key == "budget" {
				opts.Effort = "low"
			}
		}
	default:
		return opts, fmt.Errorf("unknown cost profile role")
	}
	selected := allowedModel(profile, catalog, opts.Provider, opts.Model)
	if selected.ID == "" {
		return opts, fmt.Errorf("the %s profile has no available allowed model for this choice. Update the cost profile in Settings", key)
	}
	rank, cap := effortRank(opts.Effort), effortRank(profile.MaxEffort)
	if opts.Role == "worker" || opts.Role == "learning" || opts.Role == "consult" {
		if rank == 0 || rank > cap || !slices.Contains(selected.Efforts, opts.Effort) {
			return opts, fmt.Errorf("effort %q is unsupported for %s:%s under the %s profile", opts.Effort, opts.Provider, opts.Model, key)
		}
		opts.EffortExplicit = true
		return opts, nil
	}
	if opts.Role == "intake" {
		rank = min(rank, effortRank("medium"))
	}
	if opts.Effort = supportedEffort(selected, min(rank, cap)); opts.Effort == "" {
		return opts, fmt.Errorf("no supported effort for %s:%s under the %s profile", opts.Provider, opts.Model, key)
	}
	return opts, nil
}
