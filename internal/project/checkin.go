package project

import (
	"context"
	"log/slog"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

// silence is how long a project may be silent, and an agent not take a question.
const silence = 10 * time.Minute

// checkIn asks the longest silent agent of a silent project how far it is: the
// customer can't tell long work from a hang. It tells them when that agent
// doesn't even take the question.
func (e *Engine) checkIn(ctx context.Context, now time.Time) {
	if e.chatter(ctx) == "brief" {
		return
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	last, longest := map[string]time.Time{}, map[string]*liveTurn{}
	for _, live := range e.live {
		id := live.channelID
		if live.spoke.After(last[id]) {
			last[id] = live.spoke
		}
		if first := longest[id]; !live.mute && (first == nil || live.spoke.Before(first.spoke)) {
			longest[id] = live
		}
	}
	for id, live := range longest {
		switch {
		case live.asked.IsZero() && now.Sub(last[id]) >= silence:
			live.asked = now
			live.giving.Go(func() {
				if live.steer(ctx, "The customer has read nothing new for a while and can't see whether you are stuck. Tell them now with "+postTool+
					", in one short sentence, also when nothing has changed: what you are at, how far it is and about how much longer it takes. Then go on with your work.") == nil {
					e.alive(live.member)
				}
			})
		case !live.asked.IsZero() && now.Sub(live.asked) >= silence:
			live.mute = true // until it gives a sign of life
			live.giving.Go(func() {
				if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: id, MentionOperator: true, Text: live.name +
					" hasn't answered for 10 minutes. It may be in one very long step, or stuck. You can wait, or press **Stop** and then **Resume**: it then goes on from its saved work."}); err != nil {
					slog.Warn("Could not say that an agent is silent", "error", err)
				}
			})
		}
	}
}

// alive notes a sign of life of a member whose turn runs.
func (e *Engine) alive(member string) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if live := e.live[member]; live != nil {
		live.spoke, live.asked, live.mute = time.Now(), time.Time{}, false
	}
}
