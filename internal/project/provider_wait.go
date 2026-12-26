package project

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/TKrisee/slop-machine/internal/runner"
)

// limitedProvider names the provider a failure says is out of allowance.
func limitedProvider(cause error) (string, bool) {
	var outcome *modelOutcomeError
	var limit *runner.LimitError
	switch {
	case errors.As(cause, &outcome):
		return outcome.Provider, outcome.Outcome == runner.OutcomeLimited
	case errors.As(cause, &limit):
		return limit.Provider, true
	}
	return "", false
}

// limitedProviders are all that could have taken the work. The first one that
// is back ends the wait.
func limitedProviders(cause error) (providers []string) {
	switch err := cause.(type) {
	case *modelOutcomeError:
		if err.Outcome != runner.OutcomeLimited {
			return nil
		}
		providers = append(providers, err.Provider)
	case *runner.LimitError:
		return append([]string{err.Provider}, err.Also...)
	}
	switch err := cause.(type) {
	case interface{ Unwrap() error }:
		providers = append(providers, limitedProviders(err.Unwrap())...)
	case interface{ Unwrap() []error }: // parts that ran out side by side
		for _, one := range err.Unwrap() {
			providers = append(providers, limitedProviders(one)...)
		}
	}
	return providers
}

func (e *Engine) waitForProvider(ctx context.Context, s *projectState, cause error) (bool, error) {
	providers := limitedProviders(cause)
	if len(providers) == 0 {
		return false, nil
	}
	message := "The AI allowance is used up for now. Press Resume when you have more."
	s.mu.Lock()
	for _, before := range s.limited { // whose work another provider took over
		providers = append(providers, before.Provider)
	}
	s.limited = nil // after the wait each part takes whoever is back
	s.mu.Unlock()
	slices.Sort(providers)
	providers = slices.Compact(providers)
	var until time.Time
	for _, name := range providers {
		if at := e.providerWakeAt(ctx, name); !at.IsZero() && (until.IsZero() || at.Before(until)) {
			until = at
		}
	}
	if !until.IsZero() {
		message = "The AI allowance is used up for now. Work goes on by itself on " + localTime(until) + "."
	}
	s.pause(until, message)
	s.mu.Lock()
	// Only one whose usage shows the limit can be seen to be back.
	s.Wait.Payload.Providers = slices.DeleteFunc(providers, e.providerBack(ctx))
	s.mu.Unlock()
	return true, errors.Join(e.save(ctx, s), e.progress(ctx, s, "paused", message), e.post(ctx, s, message))
}

// localTime is a time as the customer reads it on their clock.
func localTime(at time.Time) string { return at.Local().Format("Monday at 15:04") }

// providerWakeAt asks for the provider's reset, zero when none is known.
func (e *Engine) providerWakeAt(ctx context.Context, provider string) time.Time {
	router, ok := e.cfg.Runner.(interface {
		ProviderReset(context.Context, string) (time.Time, error)
	})
	if !ok || provider == "" {
		return time.Time{}
	}
	limitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if reset, err := router.ProviderReset(limitCtx, provider); err == nil && reset.After(time.Now()) {
		return reset
	}
	return time.Time{}
}

// providerBack says whether a provider is known to have usage left.
func (e *Engine) providerBack(ctx context.Context) func(string) bool {
	router, ok := e.cfg.Runner.(interface {
		ProviderLimited(context.Context, string) bool
	})
	return func(provider string) bool { return ok && !router.ProviderLimited(ctx, provider) }
}

// wakeEarly ends the waits for an allowance that is back before its reset,
// such as after the customer changed their plan.
func (e *Engine) wakeEarly(ctx context.Context, resting map[string]*leadRests) error {
	back := e.providerBack(ctx)
	for channel, rest := range resting {
		if slices.ContainsFunc(rest.providers, back) {
			delete(resting, channel)
			e.signal()
		}
	}
	states, err := e.load(ctx)
	for channel, s := range states {
		if s.Control == "" && s.Wait != nil && slices.ContainsFunc(s.Wait.Payload.Providers, back) {
			e.hand(channel, func(ctx context.Context, s *projectState) error {
				s.mu.Lock()
				s.resume()
				s.mu.Unlock()
				return e.save(ctx, s)
			})
		}
	}
	return err
}

// waitOn turns a failure into the wait it calls for and says which it chose:
// the access card, the provider's reset as a pause, or none. On a wait the
// caller stops there and returns err.
func (e *Engine) waitOn(ctx context.Context, s *projectState, cause error) (holdKind, error) {
	if handled, err := e.pauseForPermission(ctx, s, cause, ""); handled || err != nil {
		return waitAccess, err
	}
	if handled, err := e.waitForProvider(ctx, s, cause); handled {
		return waitPaused, err
	}
	return "", nil
}
