package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// costPolicy is the cost profile of a project, or of the app when projectID
// is empty, for the models offered now.
func (p *providerRuntime) costPolicy(ctx context.Context, projectID string) (costprofile.Policy, error) {
	return p.seededPolicy(ctx, projectID, projectID)
}

func (p *providerRuntime) seededPolicy(ctx context.Context, projectID, seed string) (costprofile.Policy, error) {
	settings, err := p.database.Settings(ctx)
	if err != nil {
		return costprofile.Policy{}, err
	}
	name, err := p.database.ProjectProfile(ctx, projectID)
	return costprofile.New(name, seed, settings.Profiles[name], p.catalog()), err
}

func isLead(opts runner.SessionOptions) bool { return opts.Role == "lead" || opts.Role == "intake" }

// on is opts on another model, "provider:model".
func on(opts runner.SessionOptions, model, effort string) runner.SessionOptions {
	opts.Provider, opts.Model, _ = strings.Cut(model, ":")
	opts.Effort = effort
	return opts
}

// resolve chooses the provider, model and effort of a new session.
func (p *providerRuntime) resolve(ctx context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
	settings, err := p.database.Settings(ctx)
	if err != nil {
		return opts, err
	}
	// The first intake has no project yet. Its folder is its own.
	seed := cmp.Or(opts.ProjectID, opts.CWD)
	policy, err := p.seededPolicy(ctx, opts.ProjectID, seed)
	if err != nil {
		return opts, err
	}
	if isLead(opts) {
		return p.chooseLead(opts, policy, settings)
	}
	kind := ""
	switch {
	case opts.Image:
		// Only Codex makes images. A small model at the lowest effort often reports
		// that it can't before it has tried.
		kind, opts = "Codex", on(opts, "", "")
		for _, model := range append([]string{policy.CheapModel}, policy.Models...) {
			if efforts := policy.Supported(model); opts.Model == "" && strings.HasPrefix(model, "codex:") && len(efforts) != 0 {
				opts = on(opts, model, efforts[min(1, len(efforts)-1)])
			}
		}
	case opts.Narrow && opts.Model == "":
		kind, opts = "small-edit", on(opts, policy.CheapModel, "low")
	}
	if kind != "" && opts.Model == "" {
		return opts, fmt.Errorf("the %s cost profile has no available %s model. Allow one in Settings", policy.Name, kind)
	}
	opts.Effort = cmp.Or(opts.Effort, "low")
	if err := check(policy, opts); err != nil {
		return opts, err
	}
	err = p.usable(opts, settings)
	var limit *runner.LimitError
	if !errors.As(err, &limit) || opts.Role != "worker" || opts.Image || opts.Exact || !settings.SwitchWorkersOnLimit {
		return opts, err
	}
	// Another allowed model at the same effort takes the work.
	others := policy.Models
	if opts.Narrow {
		others = policy.Small
	}
	for _, model := range costprofile.Neutral(seed, others) {
		next := on(opts, model, opts.Effort)
		if check(policy, next) != nil {
			continue
		}
		err := p.usable(next, settings)
		if err == nil {
			return next, nil
		}
		if other := (*runner.LimitError)(nil); errors.As(err, &other) {
			limit.Also = append(limit.Also, other.Provider)
		}
	}
	return opts, err
}

func check(policy costprofile.Policy, opts runner.SessionOptions) error {
	return policy.Check(opts.Provider+":"+opts.Model, opts.Effort)
}

// validate runs before each turn of an open session. A session whose choice
// the settings no longer allow opens again.
func (p *providerRuntime) validate(ctx context.Context, bound runner.SessionOptions) error {
	settings, err := p.database.Settings(ctx)
	if err != nil {
		return err
	}
	policy, err := p.costPolicy(ctx, bound.ProjectID)
	if err != nil {
		return err
	}
	if isLead(bound) && policy.LeadAt(bound.Provider+":"+bound.Model, leadEffort(bound, policy)) != bound.Effort {
		return runner.ErrChannelPolicyChanged
	}
	if !isLead(bound) {
		if err := check(policy, bound); err != nil {
			return errors.Join(runner.ErrChannelPolicyChanged, err)
		}
	}
	if bound.Role == "worker" {
		return nil // a running worker carries on below the reserve
	}
	err = p.usable(bound, settings)
	if err != nil && len(policy.Leads) > 1 {
		return errors.Join(runner.ErrChannelPolicyChanged, err) // another model can lead meanwhile
	}
	return err
}

// usable reports whether opts' provider takes a new turn now.
func (p *providerRuntime) usable(opts runner.SessionOptions, settings store.Settings) error {
	provider := p.provider(opts.Provider)
	if provider == nil || provider.cli == nil || !provider.cli.Available() {
		return fmt.Errorf("%w: %s", runner.ErrProviderUnavailable, opts.Provider)
	}
	account, reserve := p.account(opts.Provider), settings.ReservePct[opts.Provider]
	switch {
	case opts.AvoidProvider == opts.Provider || account.fresh() && account.blocked:
		return &runner.LimitError{Provider: opts.Provider, Reason: "reached its usage limit"}
	case opts.Role == "worker" && account.atReserve(reserve):
		return &runner.LimitError{Provider: opts.Provider, Reason: fmt.Sprintf("is at its %d%% reserve", reserve)}
	}
	return nil
}

// leadEffort is the most effort for a Lead turn of this kind.
func leadEffort(opts runner.SessionOptions, policy costprofile.Policy) string {
	switch {
	case opts.ReplyOnly && policy.Name == "budget":
		return "low"
	case opts.ReplyOnly || opts.Role == "intake":
		return costprofile.Lower(policy.LeadEffort, "medium")
	}
	return policy.LeadEffort
}

// chooseLead picks among the models that fit the Lead the one whose provider
// has the most usage left. Where a provider's usage isn't known, the neutral
// order decides.
func (p *providerRuntime) chooseLead(opts runner.SessionOptions, policy costprofile.Policy, settings store.Settings) (runner.SessionOptions, error) {
	var fit []runner.SessionOptions
	problem := errors.New("No capable Lead model is available. Allow one in Settings, or try again when usage resets")
	if !slices.ContainsFunc(p.providers, func(known *provider) bool { return p.account(known.name).status.SignInState != "signed_out" }) {
		problem = errors.New("Sign in to Codex or Claude on this computer first, then send your message again")
	}
	var first *runner.LimitError
	var back time.Time
	var out []string
	for _, model := range policy.Leads {
		next := on(opts, model, policy.LeadAt(model, leadEffort(opts, policy)))
		if next.Effort == "" {
			continue
		}
		err := p.usable(next, settings)
		if err == nil {
			fit = append(fit, next)
		}
		if limit := (*runner.LimitError)(nil); errors.As(err, &limit) {
			// Without a Lead the wait is for the first one that is back.
			out = append(out, limit.Provider)
			reset := p.account(next.Provider).resets(settings.ReservePct[next.Provider])
			if first == nil || back.IsZero() || !reset.IsZero() && reset.Before(back) {
				first, back = limit, reset
			}
		}
	}
	if len(fit) == 0 && first != nil {
		first.Also = out
		return opts, first
	}
	if len(fit) == 0 {
		return opts, problem
	}
	if slices.ContainsFunc(fit, func(lead runner.SessionOptions) bool { return !p.account(lead.Provider).fresh() }) {
		return fit[0], nil
	}
	return slices.MinFunc(fit, func(a, b runner.SessionOptions) int {
		return cmp.Compare(p.account(a.Provider).used(), p.account(b.Provider).used())
	}), nil
}

// resetAt reads the usage again and says when a limited provider's usage
// resets, or zero when that isn't known.
func (p *providerRuntime) resetAt(ctx context.Context, name string) (time.Time, error) {
	p.refresh(ctx)
	settings, err := p.database.Settings(ctx)
	account := p.account(name)
	if err != nil || !account.fresh() {
		return time.Time{}, err
	}
	return account.resets(settings.ReservePct[name]), nil
}

// limited reports whether a provider still has no usage for a worker, also
// when its usage isn't known.
func (p *providerRuntime) limited(ctx context.Context, name string) bool {
	settings, err := p.database.Settings(ctx)
	account := p.account(name)
	return err != nil || !account.fresh() || account.atReserve(settings.ReservePct[name])
}

// resets is when the used-up windows are full again, or zero when that isn't
// known.
func (a account) resets(reserve int) (until time.Time) {
	full := float64(100 - reserve)
	if a.blocked {
		full = 100
	}
	for _, window := range a.windows {
		if reset, err := time.Parse(time.RFC3339, window.ResetsAt); err == nil && window.UsedPct >= full && reset.After(until) {
			until = reset
		}
	}
	return until
}
