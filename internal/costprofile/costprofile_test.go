package costprofile

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

var all = []string{"low", "medium", "high", "xhigh", "max"}

// offers is what the two CLIs report today, shortened.
func offers() []store.ProviderStatus {
	return []store.ProviderStatus{
		{Provider: "codex", Installed: true, Models: []store.ProviderModel{
			{ID: "gpt-6.3-astra", IsDefault: true, Efforts: all}, {ID: "gpt-6.2-sol", Efforts: all}, {ID: "gpt-6.1-terra", Efforts: all}, {ID: "gpt-6-luna", Efforts: all}}},
		{Provider: "claude", Installed: true, Models: []store.ProviderModel{
			{ID: "opus", Efforts: all}, {ID: "fable", Efforts: all}, {ID: "sonnet", Efforts: all}, {ID: "haiku", Efforts: all}}},
	}
}

func same(got []string, want ...string) bool {
	got = slices.Clone(got)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

func TestProfilesWithoutChoices(t *testing.T) {
	small := []string{"codex:gpt-6.1-terra", "codex:gpt-6-luna", "claude:haiku"}
	for name, want := range map[string]struct {
		models, leads   []string
		parts, planning string
	}{
		"budget":   {append(small, "claude:sonnet"), []string{"claude:sonnet", "codex:gpt-6.3-astra"}, "medium", "medium"},
		"balanced": {append(small, "claude:sonnet", "codex:gpt-6.3-astra"), []string{"claude:sonnet", "codex:gpt-6.3-astra"}, "high", "high"},
		"all_in": {append(small, "claude:sonnet", "claude:opus", "claude:fable", "codex:gpt-6.3-astra", "codex:gpt-6.2-sol"),
			[]string{"claude:sonnet", "claude:opus", "claude:fable", "codex:gpt-6.3-astra", "codex:gpt-6.2-sol"}, "xhigh", "high"},
	} {
		p := New(name, "project", store.CostProfile{}, offers())
		if !same(p.Models, slices.Clone(want.models)...) || !same(p.Leads, want.leads...) || !same(p.Small, slices.Clone(small)...) ||
			p.MaxEffort != want.parts || p.LeadEffort != want.planning || !p.LeadModelAuto || !p.CheapModelAuto {
			t.Errorf("%s: %+v", name, p)
		}
	}
	if p := New("balanced", "project", store.CostProfile{}, nil); p.LeadModel != "" || p.CheapModel != "" || p.Models == nil {
		t.Errorf("without providers: %+v", p)
	}
}

func TestAutomaticModelsFavourNoProvider(t *testing.T) {
	leads, small := map[string]bool{}, map[string]bool{}
	reversed := offers()
	slices.Reverse(reversed)
	for i := range 64 {
		seed := fmt.Sprint("project-", i)
		p := New("balanced", seed, store.CostProfile{}, offers())
		if again := New("balanced", seed, store.CostProfile{}, reversed); again.LeadModel != p.LeadModel || again.CheapModel != p.CheapModel {
			t.Fatal("the order of the providers changed the choice")
		}
		leads[p.LeadModel] = true
		small[strings.SplitN(p.CheapModel, ":", 2)[0]] = true
	}
	if len(leads) != 2 || len(small) != 2 {
		t.Fatalf("one provider always won: %v %v", leads, small)
	}
}

func TestASignedOutProviderKeepsItsPlaceButGetsNoWork(t *testing.T) {
	providers := offers()
	providers[0].SignInState = "signed_out"
	p := New("balanced", "project", store.CostProfile{}, providers)
	if !slices.Contains(p.Models, "codex:gpt-6.3-astra") || p.LeadModel != "claude:sonnet" || p.CheapModel != "claude:haiku" ||
		p.Check("codex:gpt-6.3-astra", "low") == nil {
		t.Fatalf("signed out: %+v", p)
	}
}

func TestTheOperatorsChoices(t *testing.T) {
	p := New("budget", "project", store.CostProfile{Models: []string{"codex:gpt-6.1-terra", "claude:opus"}, LeadModel: "codex:gpt-6.1-terra", CheapModel: "claude:opus", MaxEffort: "low"}, offers())
	if p.LeadModel != "codex:gpt-6.1-terra" || p.CheapModel != "claude:opus" || p.LeadModelAuto || p.CheapModelAuto || len(p.Models) != 2 || p.LeadEffort != "low" {
		t.Fatalf("a choice was lost, or the lead goes above the most effort: %+v", p)
	}
	// Only small models allowed: the automatic Lead doesn't settle for one.
	if p := New("budget", "project", store.CostProfile{Models: []string{"codex:gpt-6.1-terra"}}, offers()); p.LeadModel != "" || p.CheapModel != "codex:gpt-6.1-terra" {
		t.Fatalf("the automatic lead: %+v", p)
	}
	// A lead chosen from outside the default models is allowed.
	if p := New("balanced", "project", store.CostProfile{LeadModel: "claude:opus"}, offers()); p.Check("claude:opus", "high") != nil {
		t.Fatalf("the chosen lead isn't an allowed model: %+v", p)
	}
}

func TestCheckIsTheRuleForAModelAndEffort(t *testing.T) {
	providers := []store.ProviderStatus{{Provider: "claude", Installed: true, Models: []store.ProviderModel{
		{ID: "opus", Efforts: []string{"low", "high", "xhigh"}}, {ID: "haiku", Efforts: all}}}}
	p := New("balanced", "project", store.CostProfile{Models: []string{"claude:opus", "codex:gone"}}, providers)
	for _, tc := range []struct {
		model, effort string
		allowed       bool
	}{
		{"claude:opus", "low", true},
		{"claude:opus", "high", true},
		{"claude:opus", "medium", false}, // the model hasn't this effort
		{"claude:opus", "xhigh", false},  // above the profile
		{"claude:haiku", "low", false},   // not in the profile
		{"codex:gone", "low", false},     // not offered
		{"claude:opus", "", false},
	} {
		if err := p.Check(tc.model, tc.effort); (err == nil) != tc.allowed {
			t.Errorf("%s at %q: %v", tc.model, tc.effort, err)
		}
	}
	if got := p.LeadAt("claude:opus", "medium"); got != "low" {
		t.Errorf("the lead's effort = %q", got)
	}
}

func TestMergeKeepsWhatAChangeLeavesOut(t *testing.T) {
	settings := store.Settings{Profiles: map[string]store.CostProfile{}}
	change := func(profile, fields string) error {
		return Merge(&settings, map[string]json.RawMessage{profile: json.RawMessage(fields)}, offers())
	}
	if err := change("budget", `{"models":["claude:sonnet","claude:haiku"],"leadModel":"claude:sonnet","cheapModel":"claude:haiku"}`); err != nil {
		t.Fatal(err)
	}
	if err := change("budget", `{"maxEffort":"low","cheapModel":""}`); err != nil {
		t.Fatal(err)
	}
	want := store.CostProfile{Models: []string{"claude:sonnet", "claude:haiku"}, LeadModel: "claude:sonnet", MaxEffort: "low"}
	if got := settings.Profiles["budget"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if err := change("budget", `{"models":["claude:haiku"]}`); !errors.Is(err, ErrProfileLeadRemoved) {
		t.Fatalf("removed the chosen lead: %v", err)
	}
	for profile, fields := range map[string]string{"free": `{}`, "budget": `{"maxEffort":"ultra"}`, "balanced": `{"models":[]}`, "all_in": `{"models":["claude:haiku"],"cheapModel":"claude:opus"}`} {
		if err := change(profile, fields); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s %s: %v", profile, fields, err)
		}
	}
	if got := settings.Profiles["budget"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("a refused change was kept: %+v", got)
	}
}

func TestNeutralGivesEachProviderAPlacePerRound(t *testing.T) {
	models := []string{"a:1", "a:2", "a:3", "b:1", "c:1"}
	winners := map[string]bool{}
	for i := range 64 {
		got := Neutral(fmt.Sprint(i), models)
		if !same(got, models...) || !slices.Contains(got[:3], "b:1") || !slices.Contains(got[:3], "c:1") {
			t.Fatalf("a provider with more models took another's place: %v", got)
		}
		winners[got[0][:1]] = true
	}
	if len(winners) != 3 {
		t.Fatalf("a provider never came first: %v", winners)
	}
}
