package project

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
)

// silence is how long a project may be silent, and an agent not take a question.
const silence = 10 * time.Minute

// clock is how agents read a time in the chat.
const clock = "2 Jan 15:04"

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
				if live.steer(ctx, fmt.Sprintf("The customer has read nothing new for a while and can't see whether you are stuck. It is %s, and you began at %s. Tell them now with %s"+
					", in one short sentence, also when nothing has changed: what you are at, how far it is and when you expect to be done. Then go on with your work.",
					now.Format(clock), live.began.Format(clock), postTool)) == nil {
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

// idleFor is how long few agents may work, while much waits, before the Lead
// looks at its plan again.
const idleFor = 5 * time.Minute

// idling is what a project's few agents at work leave waiting, and since when.
type idling struct {
	note  string // the ID of the app's note to the Lead about it
	since time.Time
}

// offerWork tells the Lead when workers are free while more waits than is being
// done: the rest of the milestone, and the milestones after it. The Lead
// planned that order when it knew less. It is told once for the same state, and
// what it starts makes a new one, so it looks again until it finds nothing more.
func (e *Engine) offerWork(ctx context.Context, now time.Time) error {
	states, err := e.load(ctx)
	if err != nil {
		return err
	}
	for id, s := range states {
		e.activeMu.Lock()
		busy, planning := e.reviews[s.ProjectID], e.seats[id]
		for member := range e.live {
			if strings.HasPrefix(member, workerID(store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, ""))) {
				busy++
			}
		}
		e.activeMu.Unlock()
		waiting := len(s.Plan.Parts) - len(s.Completed) - busy + len(s.Roadmap) - s.Plan.Milestone.Number
		note := fmt.Sprintf("free:%d:%d:%d", s.Plan.Milestone.Number, len(s.Completed), busy)
		if planning || s.Starting || s.Done || s.Control != "" || s.paused() || s.allHeld || s.Delivery != nil || waiting < busy+2 || len(e.slots) == cap(e.slots) {
			delete(e.idle, id)
		} else if e.idle[id].note != note {
			e.idle[id] = idling{note, now}
		} else if now.Sub(e.idle[id].since) >= idleFor {
			if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: id, ClientID: note, TargetMemberID: leadID(s.ProjectID),
				Text: "Workers are free while a lot still waits. The Lead looks at what can start now."}); err != nil {
				return err
			}
			e.signal()
		}
	}
	return nil
}

// alive notes a sign of life of a member whose turn runs.
func (e *Engine) alive(member string) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if live := e.live[member]; live != nil {
		live.spoke, live.asked, live.mute = time.Now(), time.Time{}, false
	}
}
