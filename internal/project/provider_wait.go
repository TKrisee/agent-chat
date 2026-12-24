package project

import (
	"context"
	"errors"
	"time"

	"github.com/TKrisee/agent-chat/internal/runner"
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
