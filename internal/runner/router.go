package runner

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var (
	ErrProviderUnavailable  = errors.New("provider unavailable")
	ErrProviderReserve      = errors.New("worker usage reserve reached")
	ErrProviderBlocked      = errors.New("provider reported a blocking usage limit")
	ErrChannelPolicyChanged = errors.New("cost policy changed; reopen the channel before dispatch")
)

// Router resolves a provider only when opening a fresh channel. Existing
// channels retain provider, role, schema and directory for their lifetime.
type Router struct {
	Providers map[string]Runner
	Resolve   func(context.Context, SessionOptions) (SessionOptions, error)
	Validate  func(context.Context, SessionOptions) error
	ResetAt   func(context.Context, string) (time.Time, error)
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
	if options.Provider == "" {
		options.Provider = "codex"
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

// ProviderReset returns a fresh, credible provider reset known to the controller.
func (r *Router) ProviderReset(ctx context.Context, provider string) (time.Time, error) {
	if r.ResetAt == nil {
		return time.Time{}, nil
	}
	return r.ResetAt(ctx, provider)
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
	if c.validate != nil {
		if err := c.validate(ctx, c.options); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err)
		}
	}
	return c.Channel.Start(ctx, opts)
}

// ChannelChoice exposes a router's resolved provider/model without exposing
// any account data. Direct adapters have no router choice.
func ChannelChoice(channel Channel) (provider, model string) {
	if selected, ok := unwrapRunnerChannel(channel).(*routedChannel); ok {
		return selected.options.Provider, selected.options.Model
	}
	return "", ""
}
