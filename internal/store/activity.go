package store

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type liveActivity struct {
	mu       sync.Mutex
	next     uint64
	channels map[string]*activityChannel
	changed  chan struct{}
}

type activityChannel struct {
	work  map[uint64]string
	text  string
	at    time.Time
	timer *time.Timer
}

// ActivityHandle identifies a single active operation. Its updates become
// no-ops after Clear, including completions arriving from an older operation.
type ActivityHandle struct {
	live    *liveActivity
	channel string
	id      uint64
}

func (s *Store) BeginActivity(channelID, text string) ActivityHandle {
	if strings.TrimSpace(text) == "" || channelID == "" {
		return ActivityHandle{}
	}
	a := &s.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.channels == nil {
		a.channels = map[string]*activityChannel{}
	}
	c := a.channels[channelID]
	if c == nil {
		c = &activityChannel{work: map[uint64]string{}}
		a.channels[channelID] = c
	}
	a.next++
	c.work[a.next] = activityText(text)
	a.publish(channelID, c, true)
	return ActivityHandle{live: a, channel: channelID, id: a.next}
}

func (h ActivityHandle) Update(text string) {
	if h.live == nil {
		return
	}
	text = activityText(text)
	if text == "" {
		h.Clear()
		return
	}
	a := h.live
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.channels[h.channel]
	if c == nil {
		return
	}
	if _, ok := c.work[h.id]; !ok {
		return
	}
	c.work[h.id] = text
	a.publish(h.channel, c, false)
}

func (h ActivityHandle) Clear() {
	if h.live == nil {
		return
	}
	a := h.live
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.channels[h.channel]
	if c == nil {
		return
	}
	if _, ok := c.work[h.id]; !ok {
		return
	}
	delete(c.work, h.id)
	a.publish(h.channel, c, true)
}

func activityText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > 180 {
		text = string([]rune(text)[:179]) + "…"
	}
	return text
}

func (c *activityChannel) summary() string {
	var single string
	var workers, leads int
	for _, text := range c.work {
		single = text
		if strings.HasPrefix(text, "Worker ") {
			workers++
		}
		if strings.HasPrefix(text, "Lead ") {
			leads++
		}
	}
	if len(c.work) <= 1 {
		return single
	}
	if workers+leads == len(c.work) && workers > 0 {
		if leads == 1 && workers == 1 {
			return "Lead and a worker are working"
		}
		if leads == 1 {
			return fmt.Sprintf("Lead and %d workers are working", workers)
		}
		if leads == 0 {
			return fmt.Sprintf("%d workers are working", workers)
		}
	}
	return fmt.Sprintf("%d operations are running", len(c.work))
}

// Caller holds mu. Operation start and completion bypass the
// throttle. A scheduled update computes the current state, never stale text.
func (a *liveActivity) publish(id string, c *activityChannel, immediate bool) {
	desired := c.summary()
	idle := len(c.work) == 0
	if desired == c.text && !idle {
		return
	}
	now := time.Now()
	if !immediate && !idle && c.text != "" && now.Sub(c.at) < time.Second {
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
	c.at, c.text = now, desired
	if a.changed != nil {
		close(a.changed)
	}
	a.changed = make(chan struct{})
}

func (a *liveActivity) view() (map[string]string, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	published := make(map[string]string, len(a.channels))
	for id, c := range a.channels {
		published[id] = c.text
	}
	if a.changed == nil {
		a.changed = make(chan struct{})
	}
	return published, a.changed
}

func (s *Store) VisibleActivity(ctx context.Context, principal string) (map[string]string, <-chan struct{}, error) {
	items, changed := s.activity.view()
	for id := range items {
		if _, err := lookupChannel(ctx, s.db, principal, id); err != nil {
			if err != ErrNotFound {
				return nil, nil, err
			}
			delete(items, id)
		}
	}
	return items, changed, nil
}
