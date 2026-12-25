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
func limitedProviders(cause error) []string {
	provider, _ := limitedProvider(cause)
	providers := []string{provider}
	if limit := (*runner.LimitError)(nil); errors.As(cause, &limit) {
		providers = append(append(providers, limit.Provider), limit.Also...)
	}
	return providers
}

func (e *Engine) waitForProvider(ctx context.Context, s *projectState, cause error) (bool, error) {
	provider, limited := limitedProvider(cause)
	if !limited {
		return false, nil
	}
	message := "The AI allowance is used up for now. Press Resume when you have more."
	until := e.providerWakeAt(ctx, provider)
	if !until.IsZero() {
		message = "The AI allowance is used up for now. Work goes on by itself on " + localTime(until) + "."
	}
	s.pause(until, message)
	s.mu.Lock()
	s.Wait.Payload.Providers = limitedProviders(cause)
	s.mu.Unlock()
	if err := e.save(ctx, s); err != nil {
		return true, err
	}
	if err := e.progress(ctx, s, "paused", message); err != nil {
		return true, err
	}
	return true, e.post(ctx, s, message)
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

// wakeEarly ends the waits for an allowance that is back before its reset,
// such as after the customer changed their plan.
func (e *Engine) wakeEarly(ctx context.Context, resting map[string]*leadRests) error {
	router, ok := e.cfg.Runner.(interface {
		ProviderLimited(context.Context, string) bool
	})
	if !ok {
		return nil
	}
	back := func(provider string) bool { return !router.ProviderLimited(ctx, provider) }
	for channel, rest := range resting {
		if slices.ContainsFunc(rest.providers, back) {
			delete(resting, channel)
			e.signal()
		}
	}
	states, err := e.load(ctx)
	for channel, s := range states {
		if s.Control == "" && !s.until().IsZero() && slices.ContainsFunc(s.Wait.Payload.Providers, back) {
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
