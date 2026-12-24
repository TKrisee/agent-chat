package runner

import (
	"context"
	"encoding/json"
)

// codexTurn is a Turn on the Codex app server.
type codexTurn struct {
	*Turn
	session             *session
	id, final           string
	early               []frame
	started             chan struct{}
	ready, limited      bool
	activities          map[string]Activity
	imageTransferFailed bool
	generatedImages     []string
	imageDigests        map[string][32]byte
}

func (t *codexTurn) awaitStarted(ctx context.Context) error {
	select {
	case <-t.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.session.c.w.dead:
		return ErrDisconnected
	}
}

// disconnect ends a turn whose provider broke the protocol or whose stop
// can't be confirmed. The session is closed: it is not used again.
func (t *codexTurn) disconnect(reason string) {
	t.session.c.mu.Lock()
	defer t.session.c.mu.Unlock()
	t.disconnectLocked(reason)
}

func (t *codexTurn) disconnectLocked(reason string) {
	if t.finished {
		return
	}
	t.session.closed = true
	delete(t.session.c.sessions, t.session.id)
	t.finishLocked(OutcomeDisconnected, reason)
}

func (t *codexTurn) steerTurn(ctx context.Context, input string) error {
	c := t.session.c
	c.mu.Lock()
	active := !t.finished && t.ready && !t.stalled && !t.session.closed
	c.mu.Unlock()
	if !active {
		return ErrTurnEnded
	}
	// Codex refuses the input unless expectedTurnId is its running turn.
	_, err := c.w.request(ctx, "turn/steer", map[string]any{
		"threadId": t.session.id, "expectedTurnId": t.id, "input": turnInput(input),
	})
	return err
}

func (t *codexTurn) interruptTurn(ctx context.Context) error {
	c := t.session.c
	c.mu.Lock()
	active := !t.finished && t.ready
	c.mu.Unlock()
	if !active {
		return ErrTurnEnded
	}
	_, err := c.w.request(ctx, "turn/interrupt", map[string]string{"threadId": t.session.id, "turnId": t.id})
	if err != nil {
		c.mu.Lock()
		finished := t.finished
		c.mu.Unlock()
		if finished {
			return ErrTurnEnded
		}
	}
	return err
}

func (c *Codex) notify(f frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[f.thread]
	if s == nil || s.active == nil {
		return
	}
	t := s.active
	if !t.ready {
		if len(t.early) == cap(t.events)-2 {
			t.disconnectLocked("too many notifications before turn start acknowledgement")
			return
		}
		t.early = append(t.early, f)
		return
	}
	t.handleLocked(f)
}

func (t *codexTurn) resetLocked() {
	c := t.session.c
	t.arm(c.stall, func() { t.stall(&c.mu, c.w.timeout, t.disconnect) })
}

func (t *codexTurn) emitLocked(event Event) {
	if !t.emit(event) {
		t.disconnectLocked("runner event queue is full")
	}
}

func (t *codexTurn) finishLocked(outcome, detail string) {
	if t.finished {
		return
	}
	if !t.ready {
		close(t.started)
	}
	t.session.active = nil
	t.end(Event{Outcome: outcome, Text: detail, GeneratedImages: t.generatedImages, GeneratedImageDigests: t.imageDigests})
}

func (t *codexTurn) handleLocked(f frame) {
	if t.finished || f.turn != t.id {
		return
	}
	t.resetLocked()
	if f.kind == "imageGeneration" {
		t.observeImage(f)
	}
	t.observeCodexActivity(f)
	switch f.method {
	case "item/started", "item/completed":
		switch {
		case f.kind == "agentMessage" && f.method == "item/completed" && f.phase == "final_answer":
			t.final = f.message
		}
	case "error", "turn/completed":
		if !f.willRetry && f.status != "completed" && isLimit(f.detail) {
			t.limited = true
		}
		if f.method == "error" {
			return
		}
		switch {
		case t.limited && f.status != "completed":
			t.finishLocked(OutcomeLimited, f.detail)
		case f.status == "interrupted":
			t.finishLocked(OutcomeInterrupted, "")
		case f.status != "completed":
			t.finishLocked(OutcomeFailed, f.detail)
		case t.imageTransferFailed:
			t.finishLocked(OutcomeFailed, ErrImageArtifact.Error())
		default:
			if err := checkFinal(t.final); err != nil {
				t.finishLocked(OutcomeFailed, err.Error())
			} else {
				t.emitLocked(Event{Kind: EventFinal, Data: []byte(t.final)})
				t.finishLocked(OutcomeCompleted, "")
			}
		}
	}
}

func providerErrorKind(detail string) string {
	var payload struct{ CodexErrorInfo json.RawMessage }
	if json.Unmarshal([]byte(detail), &payload) != nil {
		return ""
	}
	var name string
	if json.Unmarshal(payload.CodexErrorInfo, &name) == nil {
		return name
	}
	var variants map[string]json.RawMessage
	if json.Unmarshal(payload.CodexErrorInfo, &variants) != nil || len(variants) != 1 {
		return ""
	}
	for name := range variants {
		return name
	}
	return ""
}

func isLimit(detail string) bool {
	switch providerErrorKind(detail) {
	case "usageLimitExceeded", "rateLimitExceeded", "sessionBudgetExceeded", "apiKeySpendLimitExceeded",
		"projectSpendLimitExceeded", "organizationSpendLimitExceeded":
		return true
	default:
		return false
	}
}
