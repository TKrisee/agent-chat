package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Turn is one model turn. Events carries its activity, progress notes and
// final answer, and ends with exactly one EventEnd.
type Turn struct {
	Events            <-chan Event
	events            chan Event
	done              chan struct{}
	timer             *time.Timer
	stalled, finished bool
	outcome, why      string // set once done is closed
	scratch           *turnScratch
	steer             func(context.Context, string) error
	interrupt         func(context.Context) error
}

func newTurn(scratch *turnScratch) *Turn {
	events := make(chan Event, 512)
	return &Turn{Events: events, events: events, done: make(chan struct{}), scratch: scratch}
}

// Folders are the turn's own private home and TMPDIR, which the app empties
// after the turn; "" for a turn without them.
func (t *Turn) Folders() (home, temp string) {
	if t.scratch == nil {
		return "", ""
	}
	return t.scratch.privateHome(), t.scratch.tmp()
}

// Steer passes input into the running turn and returns once the turn has it:
// Codex takes it at once, Claude at its next tool call. ErrTurnEnded means
// the turn ended without it, so the input is new input for a later turn.
func (t *Turn) Steer(ctx context.Context, input string) error {
	if input == "" {
		return errors.New("steering input is required")
	}
	if t.steer == nil {
		return ErrTurnEnded
	}
	err := t.steer(ctx, input)
	slog.Debug("told a running turn", "text", input, "error", err)
	return err
}

func (t *Turn) Interrupt(ctx context.Context) error {
	if t.interrupt == nil {
		return ErrTurnEnded
	}
	return t.interrupt(ctx)
}

// prepareTurn checks a turn before dispatch and returns its output schema.
func prepareTurn(ctx context.Context, turn TurnOptions) ([]byte, error) {
	if turn.Input == "" {
		return nil, fmt.Errorf("%w: turn input is required", ErrTurnNotDispatched)
	}
	schema, err := outputSchema(turn.Schema)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err)
	}
	return schema, nil
}

// The methods below run under the provider's lock.

// arm starts or restarts the stall window.
func (t *Turn) arm(window time.Duration, onStall func()) {
	if t.stalled || t.finished {
		return
	}
	if t.timer == nil {
		t.timer = time.AfterFunc(window, onStall)
	} else {
		t.timer.Reset(window)
	}
}

// stall stops a turn that sent nothing for the stall window. It is
// interrupted and ends as stalled, or as disconnected when its provider
// doesn't confirm the stop. It runs on the timer, outside the lock.
func (t *Turn) stall(mu sync.Locker, timeout time.Duration, disconnect func(string)) {
	mu.Lock()
	if t.finished || t.stalled {
		mu.Unlock()
		return
	}
	t.stalled = true
	mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = t.stopAndWait(ctx, "stalled turn", disconnect)
}

// stopAndWait interrupts the turn and waits for its end. When the provider
// doesn't confirm the stop in time, disconnect ends the turn, and the reason
// (prefixed with why) is returned.
func (t *Turn) stopAndWait(ctx context.Context, why string, disconnect func(string)) error {
	if err := t.Interrupt(ctx); err != nil && !errors.Is(err, ErrTurnEnded) {
		disconnect(why + ": interruption was not acknowledged: " + err.Error())
		return err
	}
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		disconnect(why + ": no terminal event after interruption")
		return ctx.Err()
	}
}

// emit queues an event. It reports false when the queue is full.
func (t *Turn) emit(event Event) bool {
	if t.finished {
		return true
	}
	if len(t.events) >= cap(t.events)-1 {
		return false
	}
	t.events <- event
	return true
}

// end sends the turn's one EventEnd and closes it.
func (t *Turn) end(event Event) {
	if t.finished {
		return
	}
	t.finished = true
	if t.timer != nil {
		t.timer.Stop()
	}
	// Nothing a turn wrote to its scratch outlives it. A folder that can't be
	// emptied now doesn't fail the turn: the channel's close removes it.
	if event.Outcome != OutcomeDisconnected {
		if err := t.scratch.clear(); err != nil {
			slog.Warn("Could not empty the turn's scratch; it goes when the channel closes", "error", err)
		}
	}
	if t.stalled && (event.Outcome == OutcomeCompleted || event.Outcome == OutcomeInterrupted || event.Outcome == OutcomeFailed) {
		event.Outcome = OutcomeStalled
	}
	if event.Outcome == OutcomeStalled {
		event.Text = stallDetail
	}
	event.Kind, t.outcome, t.why = EventEnd, event.Outcome, event.Text
	t.events <- event
	close(t.events)
	close(t.done)
}
