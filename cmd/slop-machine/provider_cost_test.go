package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// stubCLI is a provider that is always there.
type stubCLI struct{ runner.Runner }

func (stubCLI) Available() bool { return true }
func (stubCLI) Version() string { return "1" }
func (stubCLI) Close() error    { return nil }

// runtimeWith is the provider runtime with these accounts. Reading a provider
// again doesn't change its account.
func runtimeWith(t *testing.T, accounts map[string]account) *providerRuntime {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "state.sqlite3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := &providerRuntime{database: db, data: dir}
	for _, name := range []string{"codex", "claude"} {
		if state, ok := accounts[name]; ok {
			state.status.Provider, state.status.Installed = name, true
			p.providers = append(p.providers, &provider{name: name, cli: stubCLI{}, read: func(context.Context, *account) {}, state: state})
		}
	}
	return p
}

func (p *providerRuntime) set(t *testing.T, patch store.SettingsPatch) {
	t.Helper()
	if _, err := p.database.UpdateSettingsWithCatalog(t.Context(), patch, func(settings *store.Settings) error {
		return costprofile.Merge(settings, patch.Profiles, p.catalog())
	}); err != nil {
		t.Fatal(err)
	}
}

func (p *providerRuntime) setBalanced(t *testing.T, fields string) {
	t.Helper()
	p.set(t, store.SettingsPatch{Profiles: map[string]json.RawMessage{"balanced": json.RawMessage(fields)}})
}

// used is an account with this much of its week used, resetting in an hour.
func used(percent float64, models ...string) account {
	a := account{at: time.Now(), windows: []store.UsageWindow{{Name: "week", UsedPct: percent, ResetsAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}}
	for _, model := range models {
		a.status.Models = append(a.status.Models, store.ProviderModel{ID: model, IsDefault: model == "astra", Efforts: []string{"low", "medium", "high", "xhigh"}})
	}
	return a
}

func both(codex, claude float64) map[string]account {
	return map[string]account{"codex": used(codex, "astra", "terra"), "claude": used(claude, "sonnet", "haiku")}
}

func choice(opts runner.SessionOptions) string {
	return opts.Provider + ":" + opts.Model + " " + opts.Effort
}

func worker(provider, model, effort string) runner.SessionOptions {
	return runner.SessionOptions{Role: "worker", Provider: provider, Model: model, Effort: effort, CWD: "work"}
}

func TestTheLeadRunsWhereMostUsageIsLeft(t *testing.T) {
	lead := runner.SessionOptions{Role: "lead", CWD: "work"}
	for _, tc := range []struct {
		name          string
		codex, claude float64
		want          string
	}{
		{"Codex has more", 20, 85, "codex:astra high"},
		{"Claude has more", 85, 20, "claude:sonnet high"},
	} {
		if got, err := runtimeWith(t, both(tc.codex, tc.claude)).resolve(t.Context(), lead); err != nil || choice(got) != tc.want {
			t.Errorf("%s: %s %v", tc.name, choice(got), err)
		}
	}
	// The reserve is for workers. Only a used-up account stops the Lead.
	accounts := both(97, 99)
	p := runtimeWith(t, accounts)
	if got, err := p.resolve(t.Context(), lead); err != nil || choice(got) != "codex:astra high" {
		t.Fatalf("at the reserve: %s %v", choice(got), err)
	}
	// With both used up, the wait is for the one that is back first.
	for _, first := range []string{"codex", "claude"} {
		for name, account := range accounts {
			back := time.Now().Add(48 * time.Hour)
			if name == first {
				back = time.Now().Add(time.Hour)
			}
			account.blocked, account.windows = true, []store.UsageWindow{{Name: "session", UsedPct: 100, ResetsAt: back.Format(time.RFC3339)}}
			accounts[name] = account
		}
		var limit *runner.LimitError
		if _, err := runtimeWith(t, accounts).resolve(t.Context(), lead); !errors.As(err, &limit) || limit.Provider != first || !slices.Contains(limit.Also, "codex") || !slices.Contains(limit.Also, "claude") {
			t.Fatalf("both used up, %s back first: %v", first, err)
		}
	}
	p.setBalanced(t, `{"models":["claude:haiku","codex:terra"]}`)
	if got, err := p.resolve(t.Context(), lead); err == nil {
		t.Fatalf("the automatic lead settled for %s", choice(got))
	}
	p.setBalanced(t, `{"leadModel":"claude:haiku"}`)
	if got, err := p.resolve(t.Context(), lead); err != nil || choice(got) != "claude:haiku high" {
		t.Fatalf("the operator's lead: %s %v", choice(got), err)
	}
}

func TestAProviderIsLimitedUntilItsUsageIsBack(t *testing.T) {
	accounts := both(20, 100)
	p := runtimeWith(t, accounts)
	if p.limited(t.Context(), "codex") || !p.limited(t.Context(), "claude") {
		t.Fatal("the usage that is left was judged wrongly")
	}
	old := accounts["codex"]
	old.at = time.Now().Add(-time.Hour)
	accounts["codex"] = old
	if !runtimeWith(t, accounts).limited(t.Context(), "codex") {
		t.Fatal("unknown usage counted as back")
	}
}

func TestLeadEffortFitsTheTurn(t *testing.T) {
	for _, tc := range []struct {
		profile string
		opts    runner.SessionOptions
		want    string
	}{
		{"balanced", runner.SessionOptions{Role: "lead"}, "high"},
		{"balanced", runner.SessionOptions{Role: "intake"}, "medium"},
		{"balanced", runner.SessionOptions{Role: "lead", ReplyOnly: true}, "medium"},
		{"budget", runner.SessionOptions{Role: "lead"}, "medium"},
		{"budget", runner.SessionOptions{Role: "lead", ReplyOnly: true}, "low"},
	} {
		p := runtimeWith(t, both(1, 1))
		p.set(t, store.SettingsPatch{Profile: &tc.profile})
		if got, err := p.resolve(t.Context(), tc.opts); err != nil || got.Effort != tc.want {
			t.Errorf("%s %+v: %s %v", tc.profile, tc.opts, choice(got), err)
		}
	}
}

func TestWorkersMoveToTheOtherProviderAtALimit(t *testing.T) {
	small := runner.SessionOptions{Role: "worker", Narrow: true, CWD: "work"}
	avoid := worker("codex", "astra", "medium")
	avoid.AvoidProvider = "codex"
	exact := worker("codex", "astra", "medium")
	exact.Exact = true
	for _, tc := range []struct {
		name          string
		codex, claude float64
		opts          runner.SessionOptions
		profile       string
		stay          bool
		want          string // "" when the work waits
	}{
		{name: "below the reserve", codex: 94, claude: 10, opts: worker("codex", "astra", "medium"), want: "codex:astra medium"},
		{name: "at the reserve", codex: 95, claude: 10, opts: worker("codex", "terra", "low"), profile: `{"models":["codex:terra","claude:sonnet"]}`, want: "claude:sonnet low"},
		{name: "the other way", codex: 10, claude: 95, opts: worker("claude", "sonnet", "high"), profile: `{"models":["codex:astra","claude:sonnet"]}`, want: "codex:astra high"},
		{name: "after a limit", codex: 10, claude: 10, opts: avoid, profile: `{"models":["codex:astra","claude:sonnet"]}`, want: "claude:sonnet medium"},
		{name: "both at the reserve", codex: 95, claude: 95, opts: worker("codex", "astra", "medium")},
		{name: "switching is off", codex: 95, claude: 10, opts: worker("codex", "astra", "medium"), stay: true},
		{name: "a small edit", codex: 95, claude: 10, opts: small, want: "claude:haiku low"},
		{name: "a small edit on the operator's model", codex: 95, claude: 10, opts: small, profile: `{"cheapModel":"codex:terra"}`},
		{name: "this model or none", codex: 95, claude: 10, opts: exact},
		{name: "an image", codex: 95, claude: 10, opts: runner.SessionOptions{Role: "worker", Image: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := runtimeWith(t, both(tc.codex, tc.claude))
			if tc.stay {
				off := false
				p.set(t, store.SettingsPatch{SwitchWorkersOnLimit: &off})
			}
			if tc.profile != "" {
				p.setBalanced(t, tc.profile)
			}
			got, err := p.resolve(t.Context(), tc.opts)
			var limit *runner.LimitError
			if tc.want == "" && (!errors.As(err, &limit) || limit.Provider != "codex") || tc.want != "" && (err != nil || choice(got) != tc.want) {
				t.Fatalf("%s %v", choice(got), err)
			}
		})
	}
}

func TestWorkGetsOnlyAllowedModels(t *testing.T) {
	p := runtimeWith(t, both(1, 1))
	p.setBalanced(t, `{"models":["codex:astra","claude:sonnet"],"maxEffort":"medium"}`)
	for _, opts := range []runner.SessionOptions{
		worker("claude", "haiku", "low"), worker("claude", "sonnet", "high"), worker("claude", "", "low"),
		{Role: "worker", Narrow: true}, // no small model is allowed
	} {
		if got, err := p.resolve(t.Context(), opts); err == nil {
			t.Errorf("%+v ran on %s", opts, choice(got))
		}
	}
	if got, err := p.resolve(t.Context(), runner.SessionOptions{Role: "worker", Image: true}); err != nil || choice(got) != "codex:astra medium" {
		t.Errorf("image: %s %v", choice(got), err)
	}
	p.setBalanced(t, `{"models":["claude:sonnet"]}`)
	if _, err := p.resolve(t.Context(), runner.SessionOptions{Role: "worker", Image: true}); err == nil || !strings.Contains(err.Error(), "no available Codex model") {
		t.Errorf("image without Codex: %v", err)
	}
}

func TestAnOpenSessionFollowsTheSettings(t *testing.T) {
	p := runtimeWith(t, both(1, 99))
	lead := runner.SessionOptions{Role: "lead", Provider: "claude", Model: "sonnet", Effort: "high"}
	running := worker("claude", "sonnet", "high")
	for _, opts := range []runner.SessionOptions{lead, running} {
		if err := p.validate(t.Context(), opts); err != nil {
			t.Fatalf("a session was stopped by the reserve: %+v %v", opts, err)
		}
	}
	p.setBalanced(t, `{"leadEffort":"medium"}`)
	if err := p.validate(t.Context(), lead); !errors.Is(err, runner.ErrChannelPolicyChanged) {
		t.Fatalf("the lead kept its old effort: %v", err)
	}
	p.setBalanced(t, `{"models":["codex:astra"]}`)
	if err := p.validate(t.Context(), running); !errors.Is(err, runner.ErrChannelPolicyChanged) {
		t.Fatalf("a worker kept a model that isn't allowed any more: %v", err)
	}
}

func TestALimitedProviderWaitsForItsReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	window := func(percent float64, in time.Duration) store.UsageWindow {
		return store.UsageWindow{UsedPct: percent, ResetsAt: now.Add(in).UTC().Format(time.RFC3339)}
	}
	full := account{at: now, windows: []store.UsageWindow{window(100, time.Hour), window(97, 48*time.Hour)}}
	reserve, blocked := full, full
	blocked.blocked = true
	old := full
	old.at = now.Add(-6 * time.Minute)
	passed := account{at: now, blocked: true, windows: []store.UsageWindow{window(100, -time.Second)}}
	for name, tc := range map[string]struct {
		account account
		want    time.Time
		takes   bool // whether a worker may start
	}{
		"at the reserve": {reserve, now.Add(48 * time.Hour), false},
		"used up":        {blocked, now.Add(time.Hour), false},
		"an old reading": {old, time.Time{}, true},
		"just reset":     {passed, time.Time{}, true},
	} {
		tc.account.status = used(0, "sonnet").status
		p := runtimeWith(t, map[string]account{"claude": tc.account})
		if got, err := p.resetAt(t.Context(), "claude"); err != nil || !got.Equal(tc.want) {
			t.Errorf("%s: resets %v, want %v (%v)", name, got, tc.want, err)
		}
		if _, err := p.resolve(t.Context(), worker("claude", "sonnet", "low")); (err == nil) != tc.takes {
			t.Errorf("%s: a new worker: %v", name, err)
		}
		if usage := p.usageView(t.Context())[0]; usage.AtReserve == tc.takes || usage.Fresh != !tc.takes || usage.ReservePct != 5 {
			t.Errorf("%s: shown as %+v", name, usage)
		}
	}
}
