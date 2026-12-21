package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/platform"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

const providerWindowFreshness = 5 * time.Minute

type providerRuntime struct {
	database                        *store.Store
	data                            string
	codex                           *runner.Codex
	claude                          *runner.Claude
	codexInstalled, claudeInstalled bool
	codexStartup, claudeStartup     providerStartup
	mu                              sync.RWMutex
	observed                        map[string]providerObservation
	storage                         store.Storage
	claudeMeter                     *claudeMeter
}

type providerObservation struct {
	status           store.ProviderStatus
	windows          []store.UsageWindow
	displayWindows   []store.UsageWindow
	displayAt        time.Time
	observedAt       time.Time
	blocked          bool
	hardResetAt      time.Time
	hardResetUnknown bool
}

type providerStartup struct {
	version, note string
}

func startupProviderStatus(name, command, minimum string, installed bool, err error) providerStartup {
	if !installed {
		return providerStartup{note: fmt.Sprintf("%s is missing from PATH. Install %s %s or newer and restart Agent Chat.", name, command, minimum)}
	}
	var version *runner.ProviderVersionError
	if errors.As(err, &version) {
		if version.Version == "" {
			return providerStartup{note: fmt.Sprintf("%s version could not be verified. Install %s %s or newer and restart Agent Chat.", name, command, minimum)}
		}
		return providerStartup{version: version.Version, note: fmt.Sprintf("%s %s is too old. Update to %s or newer and restart Agent Chat.", name, version.Version, minimum)}
	}
	if err != nil {
		return providerStartup{note: fmt.Sprintf("%s did not pass startup checks. Check the installed CLI and restart Agent Chat.", name)}
	}
	return providerStartup{}
}

func discoverProviders(ctx context.Context, data string, database *store.Store) *providerRuntime {
	p := &providerRuntime{database: database, data: data, observed: make(map[string]providerObservation), claudeMeter: openClaudeMeter(data)}
	codexPath, codexErr := exec.LookPath("codex")
	claudePath, claudeErr := exec.LookPath("claude")
	p.codexInstalled, p.claudeInstalled = codexErr == nil, claudeErr == nil
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		if p.codexInstalled {
			p.codex, codexErr = runner.NewCodex(ctx, runner.Config{Executable: codexPath})
		}
	}()
	go func() {
		defer group.Done()
		if p.claudeInstalled {
			capabilities := os.Getenv("AGENTCHAT_CLAUDE_CAPABILITY_DIR")
			if capabilities == "" {
				capabilities = filepath.Join(data, "provider-capabilities")
			}
			if canonical, err := privateDataDirectory(capabilities); err == nil {
				p.claude, claudeErr = runner.NewClaude(ctx, runner.Config{Executable: claudePath, ClaudeCapabilityDir: canonical})
			} else {
				p.claude, claudeErr = runner.NewClaude(ctx, runner.Config{Executable: claudePath})
			}
		}
	}()
	group.Wait()
	p.codexStartup = startupProviderStatus("Codex", "codex", runner.MinimumCodexVersion, p.codexInstalled, codexErr)
	p.claudeStartup = startupProviderStatus("Claude Code", "claude", runner.MinimumClaudeVersion, p.claudeInstalled, claudeErr)
	for _, startup := range []providerStartup{p.codexStartup, p.claudeStartup} {
		if startup.note != "" {
			slog.Warn(startup.note)
		}
	}
	p.observe(ctx, true)
	return p
}

func (p *providerRuntime) router() *runner.Router {
	providers := make(map[string]runner.Runner)
	if p.codex != nil {
		providers["codex"] = p.codex
	}
	if p.claude != nil {
		providers["claude"] = p.claude
	}
	return &runner.Router{Providers: providers, Resolve: p.resolve, Validate: p.validateCostTurn, ResetAt: p.providerReset}
}

func (p *providerRuntime) resolve(ctx context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
	settings, err := p.database.Settings(ctx, store.OperatorID)
	if err != nil {
		return opts, err
	}
	return p.resolveCostRoute(ctx, opts, settings)
}

func (p *providerRuntime) usable(ctx context.Context, provider string, opts runner.SessionOptions, reserve int) error {
	if opts.AvoidProvider == provider {
		return fmt.Errorf("%w: %s was interrupted for this attempt", runner.ErrProviderUnavailable, provider)
	}
	switch provider {
	case "codex":
		if p.codex == nil || !p.codex.Available() {
			return fmt.Errorf("%w: codex", runner.ErrProviderUnavailable)
		}
	case "claude":
		if p.claude == nil || !p.claude.Available() {
			return fmt.Errorf("%w: claude channel scope", runner.ErrProviderUnavailable)
		}
	default:
		return fmt.Errorf("%w: %s", runner.ErrProviderUnavailable, provider)
	}
	observed := p.latestObservation(ctx, provider)
	if provider == "codex" && opts.Model != "" && len(observed.status.Models) > 0 {
		found := false
		for _, item := range observed.status.Models {
			if item.ID == opts.Model {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: requested Codex model is absent from the installed catalog", runner.ErrProviderUnavailable)
		}
	}
	if observed.status.SignInState == "signed_out" {
		return fmt.Errorf("%w: %s requires sign-in", runner.ErrProviderUnavailable, provider)
	}
	fresh := recentProviderWindow(observed.observedAt)
	// A confirmed hard block applies to any new turn. The discretionary
	// reserve applies to worker and consultation dispatch and never moves a lead.
	if fresh && observed.blocked {
		return &providerHold{provider: provider, cause: runner.ErrProviderBlocked}
	}
	if fresh && (opts.Role == "worker" || opts.Role == "consult") && providerAtReserve(observed.windows, reserve) {
		return &providerHold{provider: provider, cause: runner.ErrProviderReserve, reserve: reserve}
	}
	if provider == "claude" && opts.WritableRoot != "" && !p.claude.WritesVerified() {
		if err := p.claude.VerifyWritesFor(ctx, opts.Model, opts.Effort); err != nil {
			return fmt.Errorf("%w: Claude restricted file scope: %w", runner.ErrProviderUnavailable, err)
		}
		p.mu.Lock()
		verified := p.observed["claude"]
		verified.status.SandboxState = "passed"
		verified.status.Note = ""
		p.observed["claude"] = verified
		p.mu.Unlock()
	}
	return nil
}

func (p *providerRuntime) providerReset(ctx context.Context, provider string) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	settings, err := p.database.Settings(ctx, store.OperatorID)
	if err != nil {
		return time.Time{}, err
	}
	observed := p.latestObservation(ctx, provider)
	if !recentProviderWindow(observed.observedAt) {
		return time.Time{}, nil
	}
	cutoff := float64(100 - settings.ReservePct.For(provider))
	if observed.blocked {
		if provider == "claude" {
			if observed.hardResetUnknown {
				return time.Time{}, nil
			}
			return observed.hardResetAt, nil
		}
		cutoff = 100
	}
	now := time.Now()
	var reset time.Time
	for _, window := range observed.windows {
		at, err := time.Parse(time.RFC3339, window.ResetsAt)
		if err == nil && window.UsedPct >= cutoff && at.After(now) && at.After(reset) {
			reset = at
		}
	}
	return reset, nil
}

func recentProviderWindow(at time.Time) bool {
	age := time.Since(at)
	return !at.IsZero() && age >= 0 && age <= providerWindowFreshness
}

func providerAtReserve(windows []store.UsageWindow, reserve int) bool {
	for _, window := range windows {
		if window.UsedPct >= float64(100-reserve) {
			return true
		}
	}
	return false
}

func (p *providerRuntime) observe(ctx context.Context, refreshInventory bool) {
	p.mu.RLock()
	codex := p.observed["codex"]
	claude := p.observed["claude"]
	p.mu.RUnlock()
	codex.status.Provider, claude.status.Provider = "codex", "claude"
	codex.status.Installed, claude.status.Installed = p.codexInstalled, p.claudeInstalled
	if codex.status.SignInState == "" {
		codex.status.SignInState = "unknown"
	}
	if claude.status.SignInState == "" {
		claude.status.SignInState = "unknown"
	}
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		if p.codex == nil || !p.codex.Available() {
			codex.status.Note = p.codexStartup.note
			codex.status.Version = p.codexStartup.version
			if codex.status.Note == "" {
				codex.status.Note = "Codex app-server unavailable."
			}
			return
		}
		codex.status.Version = p.codex.Version()
		codex.status.SandboxState = "passed"
		codex.status.Note = ""
		if refreshInventory {
			request, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			if raw, err := p.codex.Account(request); err == nil {
				var account struct {
					Account            json.RawMessage
					RequiresOpenAIAuth *bool
				}
				if json.Unmarshal(raw, &account) == nil && account.RequiresOpenAIAuth != nil {
					signedIn := len(account.Account) > 0 && string(account.Account) != "null"
					// No account could also mean a provider that does not require login.
					if signedIn {
						setProviderSignIn(&codex.status, true)
					} else if *account.RequiresOpenAIAuth {
						setProviderSignIn(&codex.status, false)
					} else {
						codex.status.SignInState = "unknown"
						codex.status.SignedIn = false
					}
				}
			}
			if pages, err := p.codex.Models(request); err == nil {
				codex.status.Models = modelCatalog(pages)
			}
		}
		request, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if raw, err := p.codex.RateLimits(request); err == nil {
			codex.windows, codex.blocked = codexWindows(raw)
			codex.observedAt = time.Now()
		}
	}()
	go func() {
		defer group.Done()
		if p.claude == nil || !p.claude.Available() {
			claude.status.Note = p.claudeStartup.note
			claude.status.Version = p.claudeStartup.version
			if claude.status.Note == "" {
				claude.status.Note = "Claude Code unavailable."
			}
			return
		}
		claude.status.Version = p.claude.Version()
		claude.status.Models = claudeCostModels()
		claude.status.SandboxState = "unknown"
		claude.status.Note = "Read-only available. The first requested edit verifies the installed restricted scope."
		if p.claude.WritesVerified() {
			claude.status.SandboxState = "passed"
			claude.status.Note = ""
		}
		if refreshInventory {
			request, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			if executable, err := p.claude.VerifiedExecutable(); err == nil {
				if signedIn, err := p.claudeMeter.authenticate(request, executable); err == nil {
					setProviderSignIn(&claude.status, signedIn)
				} else {
					claude.status.SignInState, claude.status.SignedIn = "unknown", false
				}
			} else {
				p.claudeMeter.setBinding("")
				claude.status.SignInState, claude.status.SignedIn = "unknown", false
			}
		}
	}()
	group.Wait()
	p.mu.Lock()
	p.observed["codex"], p.observed["claude"] = codex, claude
	p.mu.Unlock()
	p.latestObservation(ctx, "claude")
}

func setProviderSignIn(status *store.ProviderStatus, signedIn bool) {
	status.SignedIn = signedIn
	if signedIn {
		status.SignInState = "signed_in"
	} else {
		status.SignInState = "signed_out"
	}
}

func (p *providerRuntime) monitor(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	p.measureStorage(ctx)
	lastInventory := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshInventory := time.Since(lastInventory) >= 5*time.Minute
			p.observe(ctx, refreshInventory)
			if refreshInventory {
				lastInventory = time.Now()
				p.measureStorage(ctx)
			}
		}
	}
}

// Claude's stream cache can update between periodic inventory refreshes.
// Both dispatch and settings read that same latest in-memory observation.
func (p *providerRuntime) latestObservation(_ context.Context, provider string) providerObservation {
	p.mu.RLock()
	observed := p.observed[provider]
	p.mu.RUnlock()
	if provider != "claude" || p.claude == nil {
		return observed
	}
	now := time.Now()
	var receipts []meterReceipt
	if p.claudeMeter != nil {
		receipts = p.claudeMeter.restore(now)
	}
	for _, native := range p.claude.AccountRateLimits() {
		meter := decodeClaudeMeter(native)
		if p.claudeMeter == nil || p.claudeMeter.acceptsLive(meter.At) {
			receipts = append(receipts, meter)
			if p.claudeMeter != nil {
				p.claudeMeter.remember(meter)
			}
		}
	}
	return claudeObservation(observed, receipts, now)
}

func (p *providerRuntime) view(ctx context.Context) store.RuntimeView {
	settings, _ := p.database.Settings(ctx, store.OperatorID)
	p.mu.RLock()
	storage := p.storage
	p.mu.RUnlock()
	view := store.RuntimeView{Storage: storageAtVolume(storage, p.data, settings.FreeFloorGB), Usage: []store.ProviderUsage{}}
	for _, name := range []string{"codex", "claude"} {
		observation := p.latestObservation(ctx, name)
		view.Providers = append(view.Providers, observation.status)
		fresh := recentProviderWindow(observation.observedAt)
		windows := observation.windows
		observedAt := observation.observedAt
		if name == "claude" {
			windows, observedAt = observation.displayWindows, observation.displayAt
			if observedAt.IsZero() && observation.blocked {
				observedAt = observation.observedAt
			}
		}
		if windows == nil {
			windows = []store.UsageWindow{}
		}
		displayFresh := fresh && (len(windows) > 0 || observation.blocked)
		for _, window := range windows {
			displayFresh = displayFresh && (window.Fresh == nil || *window.Fresh)
		}
		reserve := settings.ReservePct.For(name)
		var seen string
		if len(windows) > 0 || observation.blocked {
			seen = observedAt.UTC().Format(time.RFC3339)
		}
		view.Usage = append(view.Usage, store.ProviderUsage{Provider: name, Windows: windows, ReservePct: reserve,
			Fresh: displayFresh, ObservedAt: seen, AtReserve: fresh && (observation.blocked || providerAtReserve(observation.windows, reserve))})
	}
	return view
}

func modelCatalog(pages [][]byte) []store.ProviderModel {
	var out []store.ProviderModel
	for _, raw := range pages {
		var page struct {
			Data []struct {
				Model, DisplayName        string
				IsDefault, Hidden         bool
				DefaultReasoningEffort    string
				SupportedReasoningEfforts []struct{ ReasoningEffort string }
			}
		}
		if json.Unmarshal(raw, &page) != nil {
			continue
		}
		for _, model := range page.Data {
			if model.Model != "" && !model.Hidden {
				var efforts []string
				for _, option := range model.SupportedReasoningEfforts {
					if effortRank(option.ReasoningEffort) > 0 {
						efforts = append(efforts, option.ReasoningEffort)
					}
				}
				out = append(out, store.ProviderModel{ID: model.Model, Label: model.DisplayName, IsDefault: model.IsDefault,
					Efforts: efforts, DefaultEffort: model.DefaultReasoningEffort})
			}
		}
	}
	return out
}

func codexWindows(raw []byte) ([]store.UsageWindow, bool) {
	type window struct {
		UsedPercent        *float64
		ResetsAt           *int64
		WindowDurationMins int
	}
	var response struct {
		RateLimits           struct{ Primary, Secondary *window }
		OrdinaryUsageAllowed *bool
	}
	if json.Unmarshal(raw, &response) != nil {
		return nil, false
	}
	var out []store.UsageWindow
	for i, w := range []*window{response.RateLimits.Primary, response.RateLimits.Secondary} {
		if w == nil || w.UsedPercent == nil || *w.UsedPercent < 0 || *w.UsedPercent > 100 {
			continue
		}
		name := []string{"Primary", "Secondary"}[i]
		minutes := w.WindowDurationMins
		switch {
		case minutes == 10080:
			name = "week"
		case minutes > 0 && minutes%60 == 0:
			name = fmt.Sprintf("%d h", minutes/60)
		case minutes >= 60:
			name = fmt.Sprintf("%d h %d min", minutes/60, minutes%60)
		case minutes > 0:
			name = fmt.Sprintf("%d min", minutes)
		}
		out = append(out, store.UsageWindow{Name: name, UsedPct: *w.UsedPercent, ResetsAt: resetTimestamp(w.ResetsAt)})
	}
	return out, response.OrdinaryUsageAllowed != nil && !*response.OrdinaryUsageAllowed
}

type providerHold struct {
	provider string
	cause    error
	reserve  int
}

func (e *providerHold) Error() string {
	if e.cause == runner.ErrProviderReserve {
		return fmt.Sprintf("%s: %s at the configured %d%% reserve", e.cause, e.provider, e.reserve)
	}
	return fmt.Sprintf("%s: %s", e.cause, e.provider)
}
func (e *providerHold) Unwrap() error        { return e.cause }
func (e *providerHold) ProviderName() string { return e.provider }

func claudeBucketName(bucket string) string {
	switch bucket {
	case "five_hour":
		return "5 h"
	case "seven_day":
		return "week"
	default:
		return "Reported window"
	}
}
func decodeClaudeMeter(native runner.ClaudeRateObservation) meterReceipt {
	var rate struct {
		Status, RateLimitType, ErrorCode string
		Utilization                      *float64
		ResetsAt                         *int64
	}
	if json.Unmarshal(native.RateLimits, &rate) != nil {
		return meterReceipt{}
	}
	switch rate.Status {
	case "allowed", "allowed_warning", "rejected", "blocked":
	default:
		return meterReceipt{}
	}
	r := meterReceipt{At: native.ObservedAt, Bucket: rate.RateLimitType, Blocked: rate.Status == "rejected" || rate.Status == "blocked"}
	if r.Bucket == "" && rate.ErrorCode == "credits_required" && r.Blocked {
		r.Bucket = "credits_required"
	}
	if rate.ResetsAt != nil && *rate.ResetsAt > 0 {
		r.Reset = time.Unix(*rate.ResetsAt, 0)
	}
	if rate.Utilization != nil && *rate.Utilization >= 0 && *rate.Utilization <= 1 {
		used := *rate.Utilization * 100
		r.UsedPct = &used
	}
	return r
}

func claudeObservation(previous providerObservation, receipts []meterReceipt, now time.Time) providerObservation {
	obs := providerObservation{status: previous.status}
	latest := make(map[string]meterReceipt)
	for _, r := range receipts {
		if r.isAccountWide() && !r.At.Before(latest[r.Bucket].At) {
			latest[r.Bucket] = r
		}
	}
	for _, bucket := range []string{"five_hour", "seven_day", "credits_required"} {
		r := latest[bucket]
		age := now.Sub(r.At)
		if r.At.IsZero() || age < 0 || (!r.Reset.IsZero() && !r.Reset.After(now)) {
			continue
		}
		fresh := age <= providerWindowFreshness
		if bucket != "credits_required" && r.UsedPct != nil && *r.UsedPct >= 0 && *r.UsedPct <= 100 && r.Reset.After(now) {
			window := store.UsageWindow{Name: claudeBucketName(bucket), UsedPct: *r.UsedPct,
				ResetsAt: r.Reset.UTC().Format(time.RFC3339), ObservedAt: r.At.UTC().Format(time.RFC3339), Fresh: &fresh}
			obs.displayWindows = append(obs.displayWindows, window)
			if r.At.After(obs.displayAt) {
				obs.displayAt = r.At
			}
			if fresh {
				obs.windows = append(obs.windows, window)
			}
		}
		if !fresh {
			continue
		}
		if r.Blocked {
			obs.blocked = true
			obs.hardResetUnknown = obs.hardResetUnknown || r.Reset.IsZero()
			if r.Reset.After(obs.hardResetAt) {
				obs.hardResetAt = r.Reset
			}
		}
		if r.At.After(obs.observedAt) {
			obs.observedAt = r.At
		}
	}
	return obs
}

func resetTimestamp(seconds *int64) string {
	if seconds == nil || *seconds <= 0 {
		return ""
	}
	return time.Unix(*seconds, 0).UTC().Format(time.RFC3339)
}

func (p *providerRuntime) measureStorage(ctx context.Context) {
	var appBytes, cacheBytes int64
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = filepath.WalkDir(p.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if err := deadline.Err(); err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return nil
			}
			appBytes += info.Size()
			relative, err := filepath.Rel(p.data, path)
			if err == nil && strings.HasPrefix(relative, "checks"+string(filepath.Separator)+"cache"+string(filepath.Separator)) {
				cacheBytes += info.Size()
			}
		}
		return nil
	})
	storage := store.Storage{AppDataGB: float64(appBytes) / 1e9, CacheGB: float64(cacheBytes) / 1e9}
	if deadline.Err() != nil {
		return
	}
	p.mu.Lock()
	p.storage = storage
	p.mu.Unlock()
}

func storageAtVolume(storage store.Storage, path string, floor *int) store.Storage {
	usage, err := platform.Disk(path)
	if err != nil {
		return storage
	}
	usage = usage.WithFreeFloor(floor)
	storage.FreeGB = float64(usage.Free) / float64(platform.GB)
	effective := float64(usage.Floor) / float64(platform.GB)
	atFloor := usage.Free < usage.Floor
	storage.FreeFloorGB, storage.AtFreeFloor = &effective, &atFloor
	return storage
}

func (p *providerRuntime) close() error {
	var err error
	if p.codex != nil {
		err = errors.Join(err, p.codex.Close())
	}
	if p.claude != nil {
		err = errors.Join(err, p.claude.Close())
	}
	return err
}
