package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/TKrisee/slop-machine/internal/debug"
)

var (
	ErrProviderUnavailable  = errors.New("provider unavailable")
	ErrChannelPolicyChanged = errors.New("cost policy changed; reopen the channel before dispatch")
)

// LimitError is a provider that takes no new turn before its usage resets.
type LimitError struct {
	Provider, Reason string
	Also             []string // others that could have taken the turn, out of usage as well
}

func (e *LimitError) Error() string { return e.Provider + " " + e.Reason }

// Router resolves a provider only when opening a fresh channel. Existing
// channels retain provider, role, schema and directory for their lifetime.
type Router struct {
	Providers map[string]Runner
	Resolve   func(context.Context, SessionOptions) (SessionOptions, error)
	Validate  func(context.Context, SessionOptions) error
	ResetAt   func(context.Context, string) (time.Time, error)
	Limited   func(context.Context, string) bool
}

var _ Runner = (*Router)(nil)

func (r *Router) Open(ctx context.Context, options SessionOptions) (Channel, error) {
	request := options
	var err error
	if r.Resolve != nil {
		options, err = r.Resolve(ctx, options)
		if err != nil {
			return nil, err
		}
	}
	if options.Provider == "" && r.Resolve == nil && len(r.Providers) == 1 {
		for provider := range r.Providers {
			options.Provider = provider
		}
	}
	if options.Provider == "" {
		return nil, fmt.Errorf("%w: no provider was selected", ErrProviderUnavailable)
	}
	provider := r.Providers[options.Provider]
	if provider == nil {
		return nil, fmt.Errorf("%w: %s", ErrProviderUnavailable, options.Provider)
	}
	channel, err := provider.Open(ctx, options)
	if err != nil {
		return nil, err
	}
	return &routedChannel{Channel: channel, options: options, validate: r.Validate, reopen: func(ctx context.Context) (Channel, error) {
		return r.Open(ctx, request)
	}}, nil
}

// ProviderReset is when a limited provider's usage resets, or zero when that
// isn't known.
func (r *Router) ProviderReset(ctx context.Context, provider string) (time.Time, error) {
	if r.ResetAt == nil {
		return time.Time{}, nil
	}
	return r.ResetAt(ctx, provider)
}

// ProviderLimited says whether a provider is still out of usage, also when
// that isn't known.
func (r *Router) ProviderLimited(ctx context.Context, provider string) bool {
	return r.Limited == nil || r.Limited(ctx, provider)
}

func (r *Router) Close() error {
	var combined error
	for _, provider := range r.Providers {
		combined = errors.Join(combined, provider.Close())
	}
	return combined
}

type routedChannel struct {
	Channel
	options  SessionOptions
	validate func(context.Context, SessionOptions) error
	reopen   func(context.Context) (Channel, error)
}

func ReopenChannel(ctx context.Context, channel Channel) (Channel, error) {
	if managed, ok := channel.(interface {
		Reopen(context.Context) (Channel, error)
	}); ok {
		return managed.Reopen(ctx)
	}

	if routed, ok := channel.(*routedChannel); ok && routed.reopen != nil {
		return routed.reopen(ctx)
	}
	return nil, errors.New("channel cannot be reopened")
}

func (c *routedChannel) Start(ctx context.Context, opts TurnOptions) (*Turn, error) {
	started := time.Now()
	if c.validate != nil {
		if err := c.validate(ctx, c.options); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err)
		}
	}
	turn, err := c.Channel.Start(ctx, opts)
	if debug.On && err == nil {
		about := []any{"role", c.options.Role, "model", c.options.Provider + ":" + c.options.Model, "effort", c.options.Effort, "folder", c.options.CWD}
		slog.Debug("turn started", about...)
		go func() {
			<-turn.done
			slog.Debug("turn ended", append(about, "took", time.Since(started).Round(time.Second), "outcome", turn.outcome, "why", turn.why)...)
		}()
	}
	return turn, err
}

// ChannelChoice exposes a router's resolved provider, model and effort without
// exposing any account data. Direct adapters have no router choice.
func ChannelChoice(channel Channel) (provider, model, effort string) {
	if selected, ok := unwrapRunnerChannel(channel).(*routedChannel); ok {
		return selected.options.Provider, selected.options.Model, selected.options.Effort
	}
	return "", "", ""
}
