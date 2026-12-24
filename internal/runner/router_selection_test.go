package runner

import (
	"context"
	"errors"
	"testing"
)

type routeSelectionFixture struct{}

func (routeSelectionFixture) Open(context.Context, SessionOptions) (Channel, error) {
	return nil, nil
}
func (routeSelectionFixture) Close() error { return nil }

func TestRouterRequiresChoiceWhenProvidersArePeers(t *testing.T) {
	router := Router{Providers: map[string]Runner{"codex": routeSelectionFixture{}, "claude": routeSelectionFixture{}}}
	if _, err := router.Open(t.Context(), SessionOptions{}); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("unresolved selection with two providers returned %v", err)
	}
	delete(router.Providers, "codex")
	channel, err := router.Open(t.Context(), SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if provider, _, _ := ChannelChoice(channel); provider != "claude" {
		t.Fatalf("single eligible adapter resolved to %q", provider)
	}
	router.Resolve = func(_ context.Context, opts SessionOptions) (SessionOptions, error) { return opts, nil }
	if _, err := router.Open(t.Context(), SessionOptions{}); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("empty explicit resolver selection returned %v", err)
	}
}
