package project

import (
	"context"

	"github.com/TKrisee/agent-chat/internal/runner"
)

type activityKey struct{}

type activityScope struct {
	update func(string)
	base   string
	actor  string
}

func (e *Engine) activity(ctx context.Context, actor, base string, channels ...string) (context.Context, func()) {
	handle := e.cfg.Store.BeginActivity(channels[0], base)
	update, clear := handle.Update, handle.Clear
	if len(channels) == 2 {
		thread := e.cfg.Store.BeginActivity(channels[1], base)
		update = func(text string) { handle.Update(text); thread.Update(text) }
		clear = func() { handle.Clear(); thread.Clear() }
	}
	return context.WithValue(ctx, activityKey{}, &activityScope{update: update, base: base, actor: actor}), clear
}

func setActivity(ctx context.Context, text string) {
	if scope, ok := ctx.Value(activityKey{}).(*activityScope); ok {
		scope.base = text
		scope.update(text)
	}
}

func activityText(actor, kind string) string {
	if actor == "Shop" {
		actor = "Shop is"
	}
	switch kind {
	case "testing":
		return actor + " running tests"
	case "command":
		return actor + " running a command"
	case "editing":
		return actor + " editing files"
	case "reading":
		return actor + " reading files"
	case "web", "web-search", "web-read":
		return actor + " looking up public documentation"
	case "working":
		return actor + " working"
	default:
		return ""
	}
}

func updateTurnActivity(scope *activityScope, items map[string]string, event runner.Event) {
	if event.Activity == nil {
		return
	}
	text := activityText(scope.actor, event.Activity.Kind)
	if text == "" {
		return
	}
	id := event.ItemID
	if id == "" {
		id = event.Activity.Kind
	}
	if event.Activity.Active {
		items[id] = text
		scope.update(text)
		return
	}
	delete(items, id)
	for id, remaining := range items {
		if id != "model" {
			scope.update(remaining)
			return
		}
	}
	scope.update(scope.base)
}
