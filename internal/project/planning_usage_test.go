package project

import (
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestPlanningNamesTheAllowedModelsAndTheUsageLeft(t *testing.T) {
	t.Parallel()
	policy := costprofile.New("budget", "", store.CostProfile{Models: []string{"codex:suitable", "claude:regular", "local:unmeasured", "missing:model"}}, []store.ProviderStatus{
		{Provider: "codex", Models: []store.ProviderModel{{ID: "suitable", Efforts: []string{"low", "medium", "high"}}}},
		{Provider: "claude", Models: []store.ProviderModel{{ID: "regular", Efforts: []string{"low"}}}},
		{Provider: "local", Models: []store.ProviderModel{{ID: "unmeasured", Efforts: []string{"low"}}}},
	})
	usage := []store.ProviderUsage{
		{Provider: "codex", Fresh: true, ReservePct: 5, Windows: []store.UsageWindow{{Name: "week", UsedPct: 89, ResetsAt: "2026-01-01T10:00:00Z"}}},
		{Provider: "claude", ReservePct: 7, Windows: []store.UsageWindow{{Name: "5 h", UsedPct: 83}}},
	}
	prompt := planCostGuidance(&policy, usage, "fixture")
	for _, expected := range []string{"Choose the model that fits the task first", "codex:suitable: low, medium\n", "claude:regular: low\n",
		"codex: week 11% remaining (resets " + time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC).Local().Format("Monday at 15:04") + "); no new workers at 5% or less.", "claude: unknown.", "local: unknown."} {
		if !strings.Contains(prompt, expected) {
			t.Errorf("guidance omitted %q: %s", expected, prompt)
		}
	}
	for _, unexpected := range []string{"17% remaining", "missing:model"} {
		if strings.Contains(prompt, unexpected) {
			t.Errorf("guidance included %q: %s", unexpected, prompt)
		}
	}
}

func TestActualChoiceDoesNotInventProvider(t *testing.T) {
	t.Parallel()
	if provider, model, _ := actualChoice(nil, ""); provider != "" || model != "" {
		t.Fatalf("invented %s:%s", provider, model)
	}
	if provider, model, _ := actualChoice(nil, "local:configured"); provider != "local" || model != "configured" {
		t.Fatalf("did not preserve qualified selection: %s:%s", provider, model)
	}
}
