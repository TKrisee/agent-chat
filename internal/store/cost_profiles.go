package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
)

var ErrProfileLeadRemoved = errors.New("switch the lead model before removing it from the profile")

type CostProfilePatch struct {
	Models     *[]string       `json:"models"`
	MaxEffort  *string         `json:"maxEffort"`
	LeadEffort *string         `json:"leadEffort"`
	LeadModel  json.RawMessage `json:"leadModel"`
	CheapModel json.RawMessage `json:"cheapModel"`
}

func validProfileName(name string) bool {
	return name == "budget" || name == "balanced" || name == "all_in"
}

func effortRank(effort string) int {
	switch effort {
	case "low":
		return 1
	case "medium":
		return 2
	case "high":
		return 3
	case "xhigh":
		return 4
	}
	return 0
}

func mergeCostProfiles(settings *Settings, patch SettingsPatch, providers []ProviderStatus) error {
	if patch.Profile != nil {
		if !validProfileName(*patch.Profile) {
			return ErrInvalid
		}
		settings.Profile = *patch.Profile
	}
	if len(patch.Profiles) == 0 {
		return nil
	}
	if settings.Profiles == nil {
		settings.Profiles = map[string]CostProfile{}
	}
	catalog := newProfileCatalog(providers)
	for name, change := range patch.Profiles {
		if !validProfileName(name) {
			return ErrInvalid
		}
		profile := settings.Profiles[name]
		if change.Models != nil {
			if len(*change.Models) == 0 || len(*change.Models) > 256 {
				return ErrInvalid
			}
			models := make([]string, 0, len(*change.Models))
			oldModels := EffectiveProfiles(settings.Profiles, providers)[name].Models
			for _, model := range *change.Models {
				model = catalog.normalize(model)
				if _, known := catalog.models[model]; (!known && !slices.Contains(oldModels, model)) || slices.Contains(models, model) {
					return ErrInvalid
				}
				models = append(models, model)
			}
			profile.Models = models
		}
		for _, effort := range []*string{change.LeadEffort, change.MaxEffort} {
			if effort != nil && effortRank(*effort) == 0 {
				return ErrInvalid
			}
		}
		setPreference(&profile.MaxEffort, change.MaxEffort)
		setPreference(&profile.LeadEffort, change.LeadEffort)
		if err := applyProfileModel(&profile.LeadModel, change.LeadModel, catalog); err != nil {
			return err
		}
		if len(change.CheapModel) != 0 {
			profile.DisableCheapModel = false
			if err := applyProfileModel(&profile.CheapModel, change.CheapModel, catalog); err != nil {
				return err
			}
		}
		settings.Profiles[name] = profile
	}
	effective := EffectiveProfiles(settings.Profiles, providers)
	for name, change := range patch.Profiles {
		profile := settings.Profiles[name]
		visible := effective[name]
		if profile.LeadEffort != "" && effortRank(profile.LeadEffort) > effortRank(visible.MaxEffort) {
			return ErrInvalid
		}
		if profile.LeadModel != "" && (change.LeadModel != nil || change.Models != nil) && !slices.Contains(visible.Models, visible.LeadModel) {
			return ErrProfileLeadRemoved
		}
		if change.LeadModel != nil && profile.LeadModel != "" && !catalog.canLead(visible.LeadModel, visible.LeadEffort) {
			return ErrInvalid
		}
		if profile.CheapModel != "" && (change.CheapModel != nil || change.Models != nil) && !slices.Contains(visible.Models, visible.CheapModel) {
			return ErrInvalid
		}
		if change.CheapModel != nil && profile.CheapModel != "" && !slices.Contains(catalog.models[visible.CheapModel].Efforts, "low") {
			return ErrInvalid
		}
	}
	return nil
}

// A null choice restores automatic mode; omission leaves the stored choice alone.
func applyProfileModel(dest *string, raw json.RawMessage, catalog profileCatalog) error {
	if len(raw) == 0 {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		*dest = ""
		return nil
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return ErrInvalid
	}
	model = catalog.normalize(model)
	if model == "" {
		return ErrInvalid
	}
	if _, known := catalog.models[model]; !known {
		return ErrInvalid
	}
	*dest = model
	return nil
}

func (s *Store) ProjectProfile(ctx context.Context, principal, projectID string) (string, error) {
	settings, err := s.Settings(ctx, principal)
	if err != nil || projectID == "" {
		return settings.Profile, err
	}
	project, _, err := lookupProjectChannel(ctx, s.db, principal, projectID)
	if err != nil {
		return "", err
	}
	if project.Profile != "" {
		return project.Profile, nil
	}
	return settings.Profile, nil
}
