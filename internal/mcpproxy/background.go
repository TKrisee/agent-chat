package mcpproxy

import (
	"context"
	"errors"
	"sync"
)

// Background runs an agent's long calls, one at a time and only during its
// turn. An agent reads a message only between two calls. So when one comes, the
// running call returns early and its work goes on; a later call gets the result.
type Background struct {
	mu       sync.Mutex
	turn     context.Context
	work     *work         // running, or ended with a result nobody has taken yet
	coming   int           // messages on their way to the agent
	unread   bool          // one came since a call last returned
	returned chan struct{} // closed while calls have to return early
}

type work struct {
	tool   string
	done   chan struct{}
	cancel context.CancelFunc
	text   string
	err    error
}

// Open takes calls for a turn, until the returned function ends the turn and
// the work that still runs.
func (b *Background) Open(ctx context.Context) func() {
	turn, cancel := context.WithCancel(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.turn, b.work, b.unread = turn, nil, false
	return func() {
		cancel()
		b.mu.Lock()
		last := b.work
		b.turn, b.work = nil, nil
		b.mu.Unlock()
		if last != nil {
			<-last.done
		}
	}
}

// Message has calls return early until the agent can have read the message.
// The returned function says that the message was handed over.
func (b *Background) Message() func() {
	if b == nil {
		return func() {}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.coming, b.unread = b.coming+1, true
	b.signal()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.coming--
		b.signal()
	}
}

// signal opens or closes the channel to match what waits.
func (b *Background) signal() {
	if b.returned == nil {
		b.returned = make(chan struct{})
	}
	open := true
	select {
	case <-b.returned:
		open = false
	default:
	}
	switch waits := b.coming > 0 || b.unread; {
	case waits && open:
		close(b.returned)
	case !waits && !open:
		b.returned = make(chan struct{})
	}
}

// Run starts a tool's work and waits for it. With join it waits for that
// tool's work that still runs instead, and a nil start only does that. early is
// what the agent reads when a message ends the call first. The work ends with
// the turn, or with a call that is given up while it waits.
func (b *Background) Run(ctx context.Context, tool string, join bool, early string, start func(context.Context) (string, error)) (string, error) {
	b.mu.Lock()
	b.signal()
	current, running := b.work, false
	if current != nil {
		select {
		case <-current.done:
		default:
			running = true
		}
	}
	switch {
	case b.turn == nil || b.turn.Err() != nil:
		b.mu.Unlock()
		return "", errors.New("this tool is available only in the active worker turn")
	case running && (!join || current.tool != tool):
		b.mu.Unlock()
		return "", errors.New("wait for the current worker command to finish")
	case start == nil && (current == nil || current.tool != tool):
		b.mu.Unlock()
		return "", errors.New("no command is running")
	case !running && start != nil:
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		current = &work{tool: tool, done: make(chan struct{}), cancel: cancel}
		b.work = current
		stop := context.AfterFunc(b.turn, cancel)
		go func() {
			defer close(current.done)
			defer cancel()
			defer stop()
			current.text, current.err = start(workCtx)
		}()
	}
	returned := b.returned
	b.mu.Unlock()

	select {
	case <-current.done:
	case <-ctx.Done():
		current.cancel()
		<-current.done
	case <-returned:
		b.mu.Lock()
		defer b.mu.Unlock()
		b.unread = false
		b.signal()
		return early, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.work == current {
		b.work = nil
	}
	return current.text, current.err
}
