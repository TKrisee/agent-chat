package store

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Activity is the line under a chat: what is being done there and since when.
// Others is how many more are at work.
type Activity struct {
	Text   string    `json:"text"`
	Since  time.Time `json:"since,omitzero"`
	Others int       `json:"others,omitempty"`
}

type liveActivity struct {
	mu       sync.Mutex
	channels map[string]*activityChannel
	changed  chan struct{}
}

type activityChannel struct {
	work  map[*ActivityHandle]bool
	shown Activity
	at    time.Time
	timer *time.Timer
}

// ActivityHandle is one agent, or the app, at work in the chats that show it.
// What it does after Clear no longer counts.
type ActivityHandle struct {
	live     *liveActivity
	channels []string
	base     Activity
	steps    []*Activity // that run now, by their start
}

func (s *Store) BeginActivity(text string, channels ...string) *ActivityHandle {
	h := &ActivityHandle{live: &s.activity, channels: channels, base: Activity{Text: excerpt(text, 179), Since: time.Now()}}
	a := h.live
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.channels == nil {
		a.channels = map[string]*activityChannel{}
	}
	for _, id := range channels {
		c := a.channels[id]
		if c == nil {
			c = &activityChannel{work: map[*ActivityHandle]bool{}}
			a.channels[id] = c
		}
		c.work[h] = true
		a.publish(id, c, true)
	}
	return h
}

// change updates the handle and the lines that show it.
func (h *ActivityHandle) change(update func()) {
	a := h.live
	a.mu.Lock()
	defer a.mu.Unlock()
	update()
	for _, id := range h.channels {
		if c := a.channels[id]; c != nil && c.work[h] {
			a.publish(id, c, false)
		}
	}
}

// Update says what the work is while no step of it runs.
func (h *ActivityHandle) Update(text string) {
	h.change(func() { h.base = Activity{Text: excerpt(text, 179), Since: time.Now()} })
}

// Step shows a step of the work until the returned function is called. Of
// several, the one that has run longest shows.
func (h *ActivityHandle) Step(text string) (done func()) {
	step := &Activity{Text: excerpt(text, 179), Since: time.Now()}
	h.change(func() { h.steps = append(h.steps, step) })
	return func() {
		h.change(func() {
			h.steps = slices.DeleteFunc(h.steps, func(other *Activity) bool { return other == step })
			h.base.Since = time.Now()
		})
	}
}

func (h *ActivityHandle) Clear() {
	a := h.live
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range h.channels {
		if c := a.channels[id]; c != nil && c.work[h] {
			delete(c.work, h)
			a.publish(id, c, true)
		}
	}
}

// line is that of the one who has been at the same step the longest.
func (c *activityChannel) line() Activity {
	var longest Activity
	for h := range c.work {
		if line := h.line(); longest.Text == "" || line.Since.Before(longest.Since) {
			longest = line
		}
	}
	longest.Others = max(0, len(c.work)-1)
	return longest
}

func (h *ActivityHandle) line() Activity {
	if len(h.steps) != 0 {
		return *h.steps[0]
	}
	return h.base
}

// Caller holds mu. Work that begins or ends bypasses the throttle. A
// scheduled update computes the current state, never stale text.
func (a *liveActivity) publish(id string, c *activityChannel, immediate bool) {
	desired := c.line()
	idle := len(c.work) == 0
	if desired == c.shown && !idle {
		return
	}
	now := time.Now()
	if !immediate && !idle && c.shown.Text != "" && now.Sub(c.at) < time.Second {
		if c.timer == nil {
			c.timer = time.AfterFunc(time.Second-now.Sub(c.at), func() {
				a.mu.Lock()
				defer a.mu.Unlock()
				if a.channels[id] != c {
					return
				}
				c.timer = nil
				a.publish(id, c, false)
			})
		}
		return
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if idle {
		delete(a.channels, id)
	}
	c.at, c.shown = now, desired
	if a.changed != nil {
		close(a.changed)
	}
	a.changed = make(chan struct{})
}

func (a *liveActivity) view() (map[string]Activity, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	published := make(map[string]Activity, len(a.channels))
	for id, c := range a.channels {
		published[id] = c.shown
	}
	if a.changed == nil {
		a.changed = make(chan struct{})
	}
	return published, a.changed
}

func (s *Store) VisibleActivity(ctx context.Context) (map[string]Activity, <-chan struct{}, error) {
	items, changed := s.activity.view()
	for id := range items {
		if _, err := lookupChannel(ctx, s.db, id); err != nil {
			if err != ErrNotFound {
				return nil, nil, err
			}
			delete(items, id)
		}
	}
	return items, changed, nil
}
