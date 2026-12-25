package project

import (
	"cmp"
	"context"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

type activityKey struct{}

// activityScope is the line that shows an agent, or the app, at work.
type activityScope struct {
	*store.ActivityHandle
	actor string
}

func (e *Engine) activity(ctx context.Context, actor, base string, channels ...string) (context.Context, func()) {
	scope := &activityScope{e.cfg.Store.BeginActivity(base, channels...), actor}
	return context.WithValue(ctx, activityKey{}, scope), scope.Clear
}

// setActor says who is on the activity line and what they do.
func setActor(ctx context.Context, actor, doing string) {
	if scope, ok := ctx.Value(activityKey{}).(*activityScope); ok {
		scope.actor = actor
		scope.Update(actor + " " + doing)
	}
}

// step shows a step of the member's work until the returned function is called.
func step(ctx context.Context, doing string) func() {
	if scope, ok := ctx.Value(activityKey{}).(*activityScope); ok && doing != "" {
		return scope.Step(scope.actor + doing)
	}
	return func() {}
}

var stepWords = map[string]string{
	"command": " is running a command",
	"editing": " is editing files",
	"reading": " is reading files",
	"web":     " is looking something up on the web",
}

// showStep shows a step that the provider reports. steps are those that run.
func showStep(ctx context.Context, steps map[string]func(), event runner.Event) {
	id := cmp.Or(event.ItemID, event.Activity.Kind)
	if done := steps[id]; done != nil {
		done()
	}
	delete(steps, id)
	if event.Activity.Active {
		steps[id] = step(ctx, stepWords[event.Activity.Kind])
	}
}
