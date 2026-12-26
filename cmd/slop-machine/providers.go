package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

type providerRuntime struct {
	database  *store.Store
	data      string
	providers []*provider // empty until discoverProviders ran
	reading   sync.Mutex  // one refresh at a time
	mu        sync.RWMutex
	storage   store.Storage
}

// provider is one of the operator's CLIs.
type provider struct {
	name  string
	cli   providerCLI // nil when its startup check failed
	read  func(context.Context, *account)
	state account // guarded by providerRuntime.mu
}

type providerCLI interface {
	runner.Runner
	Available() bool
	Version() string
}

// account is what a provider's CLI last said about itself and its usage.
type account struct {
	status  store.ProviderStatus
	windows []store.UsageWindow
	blocked bool      // the account takes no turn until a window resets
	at      time.Time // when the usage was measured
}

// fresh reports whether the usage still counts: for five minutes, and until
// one of its windows resets.
func (a account) fresh() bool {
	now := time.Now()
	return now.Sub(a.at) < 5*time.Minute && !slices.ContainsFunc(a.windows, func(window store.UsageWindow) bool {
		reset, err := time.Parse(time.RFC3339, window.ResetsAt)
		return err == nil && !reset.After(now)
	})
}

func (a account) atReserve(reserve int) bool {
	return a.fresh() && (a.blocked || a.used() >= float64(100-reserve))
}

// used is the percentage used of the fullest window.
func (a account) used() float64 {
	used := 0.0
	for _, window := range a.windows {
		used = max(used, window.UsedPct)
	}
	return used
}

// discoverProviders checks the installed CLIs and reads their accounts. Until
// it runs, p only measures storage and reports no providers.
func discoverProviders(ctx context.Context, p *providerRuntime, temp, private string) {
	config := runner.Config{TempOwner: temp, Private: private}
	codex, codexErr := runner.NewCodex(ctx, config)
	p.add("codex", "Codex", runner.MinimumCodexVersion, codex, codexErr, func(ctx context.Context, a *account) { readCodex(ctx, codex, a) })
	claude, claudeErr := runner.NewClaude(ctx, config)
	p.add("claude", "Claude Code", runner.MinimumClaudeVersion, claude, claudeErr, func(ctx context.Context, a *account) { readClaude(ctx, claude, a) })
	p.refresh(ctx)
}

func (p *providerRuntime) add(name, label, minimum string, cli providerCLI, err error, read func(context.Context, *account)) {
	status := store.ProviderStatus{Provider: name, Installed: !errors.Is(err, exec.ErrNotFound), SignInState: "unknown"}
	var version *runner.ProviderVersionError
	switch {
	case err == nil:
		status.Version = cli.Version()
	case !status.Installed:
		status.Note = fmt.Sprintf("%s is missing from PATH. Install %s %s or newer and restart Slop Machine.", label, name, minimum)
	case errors.As(err, &version):
		status.Version, status.Note = version.Version, version.Error()
	case errors.Is(err, runner.ErrClaudeFromNPM):
		status.Note = err.Error()
	default:
		status.Note = label + " did not pass startup checks. Check the installed CLI and restart Slop Machine."
	}
	if err != nil {
		cli = nil
		slog.Warn(status.Note)
	}
	p.providers = append(p.providers, &provider{name: name, cli: cli, read: read, state: account{status: status}})
}

// refresh asks every provider's CLI for its account. What a CLI doesn't
// answer in time stays as it was.
func (p *providerRuntime) refresh(ctx context.Context) {
	p.reading.Lock()
	defer p.reading.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var group sync.WaitGroup
	for _, provider := range p.providers {
		if provider.cli == nil {
			continue
		}
		group.Go(func() {
			next := p.account(provider.name)
			if provider.cli.Available() {
				provider.read(ctx, &next)
			} else {
				next.status.Note = "The CLI stopped. Restart Slop Machine."
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			provider.state = next
		})
	}
	group.Wait()
}

func (p *providerRuntime) provider(name string) *provider {
	for _, provider := range p.providers {
		if provider.name == name {
			return provider
		}
	}
	return nil
}

func (p *providerRuntime) account(name string) account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.provider(name).state
}

// monitor keeps the accounts and the storage numbers current.
func (p *providerRuntime) monitor(ctx context.Context) {
	accounts, storage := time.NewTicker(time.Minute), time.NewTicker(5*time.Minute)
	defer accounts.Stop()
	defer storage.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-accounts.C:
			p.refresh(ctx)
		case <-storage.C:
			p.measureStorage(ctx)
		}
	}
}

func (p *providerRuntime) router() *runner.Router {
	providers := make(map[string]runner.Runner)
	for _, provider := range p.providers {
		if provider.cli != nil {
			providers[provider.name] = provider.cli
		}
	}
	return &runner.Router{Providers: providers, Resolve: p.resolve, Validate: p.validate, ResetAt: p.resetAt, Limited: p.limited}
}

func (p *providerRuntime) view(ctx context.Context) store.RuntimeView {
	settings, _ := p.database.Settings(ctx)
	p.mu.RLock()
	storage := p.storage
	p.mu.RUnlock()
	return store.RuntimeView{Storage: storageAtVolume(storage, p.data, settings.FreeFloorGB), Providers: p.catalog(), Usage: p.usageView(ctx)}
}

// catalog is each provider's status with the models it offers.
func (p *providerRuntime) catalog() []store.ProviderStatus {
	var catalog []store.ProviderStatus
	for _, provider := range p.providers {
		catalog = append(catalog, p.account(provider.name).status)
	}
	return catalog
}

func (p *providerRuntime) usageView(ctx context.Context) []store.ProviderUsage {
	usage := []store.ProviderUsage{}
	settings, err := p.database.Settings(ctx)
	if err != nil {
		return usage
	}
	for _, provider := range p.providers {
		account, reserve := p.account(provider.name), settings.ReservePct[provider.name]
		view := store.ProviderUsage{Provider: provider.name, Windows: []store.UsageWindow{}, ReservePct: reserve,
			Fresh: account.fresh(), AtReserve: account.atReserve(reserve)}
		if !account.at.IsZero() {
			view.Windows = append(view.Windows, account.windows...)
			view.ObservedAt = account.at.UTC().Format(time.RFC3339)
		}
		usage = append(usage, view)
	}
	return usage
}

func (p *providerRuntime) measureStorage(ctx context.Context) {
	var appBytes int64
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
		}
		return nil
	})
	if deadline.Err() != nil {
		return
	}
	p.mu.Lock()
	p.storage = store.Storage{AppDataGB: float64(appBytes) / 1e9}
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
	return p.router().Close()
}
