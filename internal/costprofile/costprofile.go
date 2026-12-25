// Package costprofile decides which models and efforts a cost profile allows,
// and which of them fit the Lead and small edits.
package costprofile

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

// Efforts is the effort ladder, lowest first.
var Efforts = []string{"low", "medium", "high", "xhigh"}

// smallFamilies are the providers' small models. It is the one thing about a
// model that the profiles need and neither CLI reports.
var smallFamilies = []string{"haiku", "luna", "terra"}

func small(model string) bool {
	return slices.ContainsFunc(smallFamilies, func(family string) bool { return strings.Contains(model, family) })
}

// limits are each profile's own most effort for parts and for the Lead.
var limits = map[string]struct{ parts, lead string }{
	"budget":   {"medium", "medium"},
	"balanced": {"high", "high"},
	"all_in":   {"xhigh", "high"},
}

// Policy is a cost profile applied to the models the providers offer now.
// Models are named "provider:model".
type Policy struct {
	store.CostProfile
	Name string
	// Leads and Small are the models for the Lead and for small edits: the
	// one the operator chose, or every one that fits, in neutral order.
	Leads, Small []string
	offered      map[string][]string // each usable model's efforts
}

// New applies the profile called name, with the operator's choices, to what
// the providers offer. The same seed always gives the same order.
func New(name, seed string, chosen store.CostProfile, providers []store.ProviderStatus) Policy {
	p := Policy{CostProfile: chosen, Name: name, offered: map[string][]string{}}
	limit := limits[name]
	p.MaxEffort = cmp.Or(chosen.MaxEffort, limit.parts)
	p.LeadEffort = Lower(cmp.Or(chosen.LeadEffort, limit.lead), p.MaxEffort)
	p.LeadModelAuto, p.CheapModelAuto = chosen.LeadModel == "", chosen.CheapModel == ""

	// Without a choice of models, Budget has the cheaper ones, Balanced adds
	// each provider's own default, and All-in has them all. A default that
	// Budget leaves out can still be its Lead.
	standard, spare := []string{}, []string{}
	for _, provider := range providers {
		for _, model := range provider.Models {
			id := provider.Provider + ":" + model.ID
			if provider.SignInState != "signed_out" {
				p.offered[id] = model.Efforts
			}
			if name == "all_in" || small(id) || id == "claude:sonnet" || model.IsDefault && name == "balanced" ||
				id == chosen.LeadModel || id == chosen.CheapModel {
				standard = append(standard, id)
			} else if model.IsDefault {
				spare = append(spare, id)
			}
		}
	}
	able := chosen.Models
	if chosen.Models == nil {
		p.Models, able = standard, slices.Concat(standard, spare)
	}
	p.Leads, p.Small = []string{chosen.LeadModel}, []string{chosen.CheapModel}
	if p.LeadModelAuto {
		p.Leads = Neutral(seed, slices.DeleteFunc(slices.Clone(able), func(id string) bool { return small(id) || p.offered[id] == nil }))
	}
	if p.CheapModelAuto {
		p.Small = Neutral(seed, slices.DeleteFunc(slices.Clone(p.Models), func(id string) bool { return !small(id) || p.Check(id, "low") != nil }))
	}
	p.LeadModel, p.CheapModel = first(p.Leads), first(p.Small)
	return p
}

func first(models []string) string {
	if len(models) == 0 {
		return ""
	}
	return models[0]
}

// Lower is the lower of two efforts.
func Lower(a, b string) string {
	if slices.Index(Efforts, b) < slices.Index(Efforts, a) {
		return b
	}
	return a
}

// Supported lists the efforts a worker may use model at, lowest first. It is
// empty for a model that the profile doesn't allow or no provider offers.
func (p Policy) Supported(model string) []string {
	if !slices.Contains(p.Models, model) {
		return nil
	}
	return p.upTo(model, p.MaxEffort)
}

func (p Policy) upTo(model, limit string) []string {
	return slices.DeleteFunc(slices.Clone(Efforts[:slices.Index(Efforts, limit)+1]), func(effort string) bool {
		return !slices.Contains(p.offered[model], effort)
	})
}

// Check is the one rule for whether a worker may run on model at effort, when
// a plan names them and again when a turn starts.
func (p Policy) Check(model, effort string) error {
	if slices.Contains(p.Supported(model), effort) {
		return nil
	}
	return fmt.Errorf("%s at %s effort is not available in the %s cost profile. Check the provider's sign-in and the profile in Settings", model, effort, p.Name)
}

// LeadAt is the highest effort up to limit that the Lead may use model at, or
// "" when the Lead can't run on it.
func (p Policy) LeadAt(model, limit string) string {
	efforts := p.upTo(model, limit)
	if !slices.Contains(p.Leads, model) || len(efforts) == 0 {
		return ""
	}
	return efforts[len(efforts)-1]
}

// Neutral orders models so that no provider or model is preferred: by hash,
// one of each provider per round. The same seed always gives the same order.
func Neutral(seed string, models []string) []string {
	hash := func(name string) string {
		sum := sha256.Sum256([]byte(seed + "\x00" + name))
		return string(sum[:])
	}
	provider := func(model string) string { name, _, _ := strings.Cut(model, ":"); return name }
	order := slices.SortedFunc(slices.Values(models), func(a, b string) int { return cmp.Compare(hash(a), hash(b)) })
	round, seen := map[string]int{}, map[string]int{}
	for _, model := range order {
		round[model] = seen[provider(model)]
		seen[provider(model)]++
	}
	slices.SortFunc(order, func(a, b string) int {
		return cmp.Or(cmp.Compare(round[a], round[b]), cmp.Compare(hash(provider(a)), hash(provider(b))))
	})
	return order
}

// Profiles are the cost profiles as Settings shows them.
func Profiles(chosen map[string]store.CostProfile, providers []store.ProviderStatus) map[string]store.CostProfile {
	out := make(map[string]store.CostProfile, len(limits))
	for name := range limits {
		out[name] = New(name, "settings", chosen[name], providers).CostProfile
	}
	return out
}

var ErrProfileLeadRemoved = errors.New("switch the lead model before removing it from the profile")

// Merge applies a change to the operator's choices. A field that the change
// leaves out stays, and an empty model is chosen automatically.
func Merge(settings *store.Settings, changes map[string]json.RawMessage, providers []store.ProviderStatus) error {
	for name, change := range changes {
		profile := settings.Profiles[name]
		profile.Models = slices.Clone(profile.Models) // json reuses the slice
		if _, known := limits[name]; !known || json.Unmarshal(change, &profile) != nil ||
			profile.Models != nil && len(profile.Models) == 0 ||
			!slices.Contains(Efforts, cmp.Or(profile.MaxEffort, "low")) || !slices.Contains(Efforts, cmp.Or(profile.LeadEffort, "low")) {
			return store.ErrInvalid
		}
		allowed := New(name, "", profile, providers).Models
		if profile.LeadModel != "" && !slices.Contains(allowed, profile.LeadModel) {
			return ErrProfileLeadRemoved
		}
		if profile.CheapModel != "" && !slices.Contains(allowed, profile.CheapModel) {
			return store.ErrInvalid
		}
		settings.Profiles[name] = profile
	}
	return nil
}
