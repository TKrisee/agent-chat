package runtimeapi

import (
	"context"
	"time"
)

// CommandEvent is a bounded display summary of a provider-observed command.
// Neither raw arguments nor tool output are part of this contract.
type CommandEvent struct {
	ID, Command, CWD, Status string
	At                       time.Time
	ExitCode                 *int
}

type commandObserverKey struct{}

func WithCommandObserver(ctx context.Context, observer func(CommandEvent) error) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, commandObserverKey{}, observer)
}

func HasCommandObserver(ctx context.Context) bool {
	_, ok := ctx.Value(commandObserverKey{}).(func(CommandEvent) error)
	return ok
}

func ObserveCommand(ctx context.Context, event CommandEvent) error {
	if observer, ok := ctx.Value(commandObserverKey{}).(func(CommandEvent) error); ok {
		return observer(event)
	}
	return nil
}
