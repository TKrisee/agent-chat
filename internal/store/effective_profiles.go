package store

import "slices"

var profileKeys = []string{"budget", "balanced", "all_in"}

// EconomyModels is the preference order for known economy options. A name is
// used only if the corresponding live catalog or documented alias is present.
func EconomyModels() []string {
	return []string{"codex:gpt-6.1-terra", "codex:gpt-5.4-mini", "claude:haiku"}
}

type profileCatalog struct {
	models   map[string]ProviderModel
	defaults map[string]string
	order    []string
}

func newProfileCatalog(providers []ProviderStatus) profileCatalog {
	catalog := profileCatalog{models: map[string]ProviderModel{}, defaults: map[string]string{}}
	for _, name := range []string{"codex", "claude"} {
		var keys []string
		for _, provider := range providers {
			if provider.Provider != name || !provider.Installed {
				continue
			}
			for _, model := range provider.Models {
				if model.ID == "" {
					continue
				}
				key := name + ":" + model.ID
				if _, exists := catalog.models[key]; !exists {
					keys = append(keys, key)
				}
				catalog.models[key] = model
			}
		}
		slices.Sort(keys)
		catalog.order = append(catalog.order, keys...)
		for _, key := range keys {
			if model := catalog.models[key]; model.IsDefault {
				catalog.defaults[name+":default"] = key
				break
			}
		}
	}
	return catalog
}

func (c profileCatalog) normalize(model string) string {
	if name, ok := c.defaults[model]; ok {
		return name
	}
	return model
}

func (c profileCatalog) canLead(name, effort string) bool {
	max := effortRank(effort)
	return slices.ContainsFunc(c.models[name].Efforts, func(value string) bool {
		rank := effortRank(value)
		return rank > 0 && rank <= max
	})
}

func (c profileCatalog) autoLead(profile CostProfile, key string) string {
	eligible := func(name string) bool {
		return slices.Contains(profile.Models, name) && c.canLead(name, profile.LeadEffort)
	}
	if key == "budget" {
		for _, name := range EconomyModels() {
			if eligible(name) {
				return name
			}
		}
	}
	// The catalog has no strength ranking. Prefer an eligible installed
	// provider default, then the first eligible stable catalog identity.
	for _, name := range []string{c.defaults["codex:default"], c.defaults["claude:default"]} {
		if eligible(name) {
			return name
		}
	}
	for _, name := range c.order {
		if eligible(name) {
			return name
		}
	}
	return ""
}

func EffectiveProfiles(configured map[string]CostProfile, providers []ProviderStatus) map[string]CostProfile {
	limits := []CostProfile{
		{MaxEffort: "medium", LeadEffort: "medium", Models: []string{}},
		{MaxEffort: "high", LeadEffort: "high", Models: []string{}},
		{MaxEffort: "xhigh", LeadEffort: "high", Models: []string{}},
	}
	catalog := newProfileCatalog(providers)
	economy := EconomyModels()
	for _, name := range catalog.order {
		cheap := slices.Contains(economy, name)
		if cheap || name == "claude:sonnet" {
			limits[0].Models = append(limits[0].Models, name)
		}
		if cheap || catalog.models[name].IsDefault {
			limits[1].Models = append(limits[1].Models, name)
		}
		limits[2].Models = append(limits[2].Models, name)
	}
	out := make(map[string]CostProfile, len(profileKeys))
	for i, key := range profileKeys {
		p := limits[i]
		edit := configured[key]
		if edit.Models != nil {
			p.Models = []string{}
			for _, name := range edit.Models {
				name = catalog.normalize(name)
				if !slices.Contains(p.Models, name) {
					p.Models = append(p.Models, name)
				}
			}
		}
		if edit.MaxEffort != "" {
			p.MaxEffort = edit.MaxEffort
		}
		if edit.LeadEffort != "" {
			p.LeadEffort = edit.LeadEffort
		} else if effortRank(p.LeadEffort) > effortRank(p.MaxEffort) {
			p.LeadEffort = p.MaxEffort
		}
		p.LeadModelAuto = edit.LeadModel == ""
		p.LeadModel = catalog.normalize(edit.LeadModel)
		if p.LeadModelAuto {
			p.LeadModel = catalog.autoLead(p, key)
		}
		if !edit.DisableCheapModel {
			p.CheapModelAuto = edit.CheapModel == ""
			p.CheapModel = catalog.normalize(edit.CheapModel)
			if p.CheapModelAuto {
				for _, name := range economy {
					if slices.Contains(p.Models, name) && slices.Contains(catalog.models[name].Efforts, "low") {
						p.CheapModel = name
						break
					}
				}
			}
		}
		out[key] = p
	}
	return out
}
