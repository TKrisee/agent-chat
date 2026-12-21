package project

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

func (e *Engine) waitForProvider(ctx context.Context, s *projectState, cause error) (bool, error) {
	if s.Quarantine != "" {
		return false, nil
	}
	var outcome *modelOutcomeError
	if !errors.As(cause, &outcome) {
		var hold interface{ ProviderName() string }
		if !(errors.Is(cause, runner.ErrProviderBlocked) || errors.Is(cause, runner.ErrProviderReserve)) || !errors.As(cause, &hold) {
			return false, nil
		}
		outcome = &modelOutcomeError{Outcome: runner.OutcomeLimited, Detail: cause.Error(), Provider: hold.ProviderName()}
	}
	var status, message string
	switch outcome.Outcome {
	case runner.OutcomeStalled:
		if s.StallRestarts >= 1 {
			return false, nil
		}
		s.StallRestarts++
		e.releaseLead(s.ProjectID)
		s.WakeAt = time.Now().Add(time.Second)
		status, message = "waiting", "Provider stayed silent after retry; rescheduling once in a fresh session."
	case runner.OutcomeLimited:
		status, message = "paused", "Provider allowance is exhausted. Resume once access is available."
		s.WakeAt = e.providerWakeAt(ctx, outcome.Provider)
		if !s.WakeAt.IsZero() {
			message = "Provider allowance is exhausted. Work will resume after its reported reset."
		}
	default:
		return false, nil
	}
	s.Parked = true
	if err := e.save(ctx, s, ""); err != nil {
		return true, err
	}
	if err := e.progress(ctx, s, status, message); err != nil {
		return true, err
	}
	return true, e.post(ctx, s, message)
}

func (e *Engine) providerWakeAt(ctx context.Context, provider string) time.Time {
	limitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if router, ok := e.cfg.Runner.(interface {
		ProviderReset(context.Context, string) (time.Time, error)
	}); ok && provider != "" {
		reset, err := router.ProviderReset(limitCtx, provider)
		if err == nil && reset.After(time.Now()) {
			return reset
		}
		return time.Time{}
	}
	if direct, ok := e.cfg.Runner.(interface {
		RateLimits(context.Context) ([]byte, error)
	}); ok {
		payload, err := direct.RateLimits(limitCtx)
		if err == nil {
			return providerReset(payload, time.Now())
		}
	}
	return time.Time{}
}

func providerReset(payload []byte, now time.Time) time.Time {
	type window struct {
		UsedPercent int
		ResetsAt    int64
	}
	var limits struct {
		RateLimits struct{ Primary, Secondary *window }
	}
	if json.Unmarshal(payload, &limits) != nil {
		return time.Time{}
	}
	var reset time.Time
	for _, w := range []*window{limits.RateLimits.Primary, limits.RateLimits.Secondary} {
		if w == nil || w.UsedPercent < 100 || w.ResetsAt <= 0 {
			continue
		}
		t := time.Unix(w.ResetsAt, 0)
		if t.After(now) && t.After(reset) {
			reset = t
		}
	}
	return reset
}

func (e *Engine) runProjectMessage(ctx context.Context, s *projectState, message store.Message, handle func(context.Context, *projectState, store.Message) error) error {
	cause := handle(ctx, s, message)
	if cause == nil || ctx.Err() != nil {
		return cause
	}
	if handled, err := e.waitForProvider(ctx, s, cause); handled {
		if !s.WakeAt.IsZero() {
			return err
		}
		return errors.Join(cause, err)
	}
	return cause
}
