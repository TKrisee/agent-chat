package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
)

// claudeSteer is input waiting for a running Claude turn's next tool call.
type claudeSteer struct {
	input     string
	delivered chan error // nil once the hook handed it over, else ErrTurnEnded
}

// steerTurn queues input for a running Claude turn and returns once the
// PostToolUse hook (claude_steer.go) has handed it to Claude at the
// turn's next tool call, or with ErrTurnEnded when the turn ended first. When
// ctx ends sooner the input is taken back, unless it is just being handed over.
func (s *claudeChannel) steerTurn(ctx context.Context, r *claudeRun, input string) error {
	s.mu.Lock()
	if s.active != r || r.interrupted || r.stalled {
		s.mu.Unlock()
		return ErrTurnEnded
	}
	steer := &claudeSteer{input: input, delivered: make(chan error, 1)}
	r.steered = append(r.steered, steer)
	s.mu.Unlock()
	select {
	case err := <-steer.delivered:
		return err
	case <-ctx.Done():
		s.mu.Lock()
		i := slices.Index(r.steered, steer)
		if i >= 0 {
			r.steered = slices.Delete(r.steered, i, i+1)
		}
		s.mu.Unlock()
		if i < 0 {
			return <-steer.delivered
		}
		return ctx.Err()
	}
}

type claudeFrame struct {
	Type             string
	Subtype          string
	TerminalReason   string                  `json:"terminal_reason"`
	IsError          *bool                   `json:"is_error"`
	StructuredOutput json.RawMessage         `json:"structured_output"`
	RateLimit        struct{ Status string } `json:"rate_limit_info"`
	Message          json.RawMessage
	RequestID        string `json:"request_id"`
	Request          json.RawMessage
	Response         struct {
		RequestID string `json:"request_id"`
		Subtype   string
		Response  json.RawMessage
	}
}

func (s *claudeChannel) interrupt(ctx context.Context, r *claudeRun) error {
	s.mu.Lock()
	if s.active != r {
		s.mu.Unlock()
		return ErrTurnEnded
	}
	if r.control != nil {
		ack := r.control
		s.mu.Unlock()
		return s.waitAck(ctx, ack)
	}
	if r.interrupted {
		s.mu.Unlock()
		return nil
	}
	ack := &claudeAck{id: rand.Text(), done: make(chan struct{})}
	r.control, r.interrupted = ack, true
	s.mu.Unlock()
	err := s.proc.writeLine(ctx, map[string]any{"type": "control_request", "request_id": ack.id, "request": map[string]string{"subtype": "interrupt"}})
	if err == nil {
		err = s.waitAck(ctx, ack)
	}
	if err != nil && !errors.Is(err, ErrTurnEnded) {
		s.disconnect(r, "Claude interruption was not acknowledged")
	}
	return err
}

func (s *claudeChannel) waitAck(ctx context.Context, ack *claudeAck) error {
	ctx, cancel := context.WithTimeout(ctx, s.parent.requestTimeout)
	defer cancel()
	select {
	case <-ack.done:
		return ack.err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.proc.dead:
		return ErrDisconnected
	}
}

func (s *claudeChannel) resetLocked(r *claudeRun) {
	r.arm(s.parent.stallTimeout, func() {
		r.stall(&s.mu, s.parent.requestTimeout, func(detail string) { s.disconnect(r, detail) })
	})
}

// disconnect ends a turn whose provider broke the protocol or whose stop
// can't be confirmed. The CLI process is killed: the channel is not used again.
func (s *claudeChannel) disconnect(r *claudeRun, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == r {
		s.disconnectLocked(r, detail)
	}
}

func (s *claudeChannel) consume(f claudeFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.active
	if f.Type == "result" && r == nil {
		s.disconnectLocked(nil, "Claude reported an unbound result")
		return
	}
	if r == nil {
		return
	}
	if f.Type == "rate_limit_event" {
		r.limited = r.limited || f.RateLimit.Status == "rejected" || f.RateLimit.Status == "blocked"
		return
	}
	s.resetLocked(r)
	switch f.Type {
	case "user":
		results := claudeToolResults(f.Message)
		s.finishClaudeActivitiesLocked(r, results)
	case "control_response":
		if r.control != nil && f.Response.RequestID == r.control.id {
			var err error
			if f.Response.Subtype != "success" {
				err = errors.New("Claude rejected the interrupt")
			}
			r.control.resolve(err)
			r.control = nil
		}
	case "assistant":
		var blocks []struct {
			Type, Name, ID string
		}
		var message struct{ Content json.RawMessage }
		if json.Unmarshal(f.Message, &message) == nil && json.Unmarshal(message.Content, &blocks) == nil {
			for _, block := range blocks {
				if s.active != r {
					return
				}
				if block.Type == "tool_use" {
					s.startClaudeActivityLocked(r, block.ID, block.Name)
				}
			}
		}
	case "control_request":
		var request struct {
			Subtype    string
			CallbackID string `json:"callback_id"`
			Input      struct {
				Tool string `json:"tool_name"`
			}
		}
		if json.Unmarshal(f.Request, &request) != nil || request.Subtype != "hook_callback" || request.CallbackID != steerCallback {
			s.disconnectLocked(r, "Claude requested an unsupported approval or control operation")
			return
		}
		var steered []*claudeSteer
		if request.Input.Tool != finalTool {
			steered, r.steered = r.steered, nil
		}
		go s.answerSteering(r.ctx, steered, f.RequestID)
	case "result":
		s.resultLocked(r, f)
	}
}

// claudeToolResult is a tool_result block of a user frame.
type claudeToolResult struct {
	ID      string `json:"tool_use_id"`
	IsError bool   `json:"is_error"`
}

func claudeToolResults(raw json.RawMessage) []claudeToolResult {
	var message struct {
		Content []struct {
			Type string
			claudeToolResult
		}
	}
	if json.Unmarshal(raw, &message) != nil {
		return nil
	}
	var results []claudeToolResult
	for _, block := range message.Content {
		if block.Type == "tool_result" {
			results = append(results, block.claudeToolResult)
		}
	}
	return results
}

func (s *claudeChannel) disconnectLocked(r *claudeRun, detail string) {
	s.closed = true
	s.proc.stop()
	if r != nil {
		s.finishLocked(r, OutcomeDisconnected, detail)
	}
}

func (s *claudeChannel) resultLocked(r *claudeRun, f claudeFrame) {
	switch {
	case r.limited && (f.IsError == nil || *f.IsError || f.Subtype != "success"):
		s.finishLocked(r, OutcomeLimited, "Claude reported a blocking usage limit")
	case r.interrupted && (f.TerminalReason == "aborted_streaming" || f.TerminalReason == "interrupted"):
		s.finishLocked(r, OutcomeInterrupted, "")
	case f.IsError == nil || *f.IsError || f.Subtype != "success":
		s.finishLocked(r, OutcomeFailed, "Claude reported an unsuccessful terminal result")
	default:
		if err := checkFinal(string(f.StructuredOutput)); err != nil {
			s.finishLocked(r, OutcomeFailed, err.Error())
			return
		}
		s.emitLocked(r, Event{Kind: EventFinal, Data: f.StructuredOutput})
		if s.active == r {
			s.finishLocked(r, OutcomeCompleted, "")
		}
	}
}

func (s *claudeChannel) emitLocked(r *claudeRun, event Event) {
	if s.active == r && !r.emit(event) {
		s.disconnectLocked(r, "Claude runner event queue is full")
	}
}

func (s *claudeChannel) finishLocked(r *claudeRun, outcome, detail string) {
	if s.active != r {
		return
	}
	if r.control != nil {
		r.control.resolve(ErrTurnEnded)
	}
	for _, steer := range r.steered {
		steer.delivered <- ErrTurnEnded
	}
	r.steered = nil
	r.end(Event{Outcome: outcome, Text: detail})
	s.active = nil
}
