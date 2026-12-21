package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrClaudeSteerUnconfirmed means the correction might have reached Claude.
// Callers must reconcile it before sending the same text again.
var ErrClaudeSteerUnconfirmed = errors.New("Claude steering was not confirmed")

type claudeFrame struct {
	Type             string
	Subtype          string
	UUID             string
	SessionID        string          `json:"session_id"`
	TerminalReason   string          `json:"terminal_reason"`
	IsError          *bool           `json:"is_error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            json.RawMessage
	RateLimit        json.RawMessage `json:"rate_limit_info"`
	Tools            []string
	Message          json.RawMessage
	Event            json.RawMessage
	Response         struct {
		RequestID string `json:"request_id"`
		Subtype   string
	}
	ToolResult json.RawMessage `json:"tool_use_result"`
}

func (s *claudeChannel) steer(ctx context.Context, r *claudeRun, input string) error {
	if input == "" {
		return errors.New("steering input is required")
	}
	// The CLI can queue a steering message as a new turn. Do not risk
	// running that unbound turn with file-write permissions.
	if s.opts.WritableRoot != "" {
		return errors.New("Claude steering requires a read-only channel")
	}
	id, err := claudeMessageID()
	if err != nil {
		return err
	}
	ack := &claudeAck{id: id, done: make(chan struct{})}
	s.mu.Lock()
	if s.closed || s.active != r || r.interrupted || r.steeringUnavailable() {
		s.mu.Unlock()
		return ErrTurnEnded
	}
	r.steer = ack
	s.mu.Unlock()
	if err := s.send(ctx, claudeUser(id, input)); err != nil {
		s.failUnconfirmed(r, "Claude steering delivery could not be confirmed")
		return errors.Join(ErrClaudeSteerUnconfirmed, err)
	}
	if err := s.waitAck(ctx, ack); err != nil {
		s.failUnconfirmed(r, "Claude steering acknowledgement was not confirmed")
		return errors.Join(ErrClaudeSteerUnconfirmed, err)
	}
	return nil
}

func (r *claudeRun) steeringUnavailable() bool { return r.steer != nil || r.stalled }

func (s *claudeChannel) interrupt(ctx context.Context, r *claudeRun) error {
	id, err := claudeMessageID()
	if err != nil {
		return err
	}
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
	ack := &claudeAck{id: id, done: make(chan struct{})}
	r.control, r.interrupted = ack, true
	s.mu.Unlock()
	err = s.send(ctx, map[string]any{"type": "control_request", "request_id": id, "request": map[string]string{"subtype": "interrupt"}})
	if err == nil {
		err = s.waitAck(ctx, ack)
	}
	if err != nil && !errors.Is(err, ErrTurnEnded) {
		s.failUnconfirmed(r, "Claude interruption was not acknowledged")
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
	case <-s.dead:
		return ErrDisconnected
	}
}

func (s *claudeChannel) resetLocked(r *claudeRun) {
	if r.stalled {
		return
	}
	r.deadline = r.check.idleDeadline(time.Now().Add(s.parent.stallTimeout))
	if r.timer == nil {
		r.timer = time.AfterFunc(time.Until(r.deadline), func() { s.onStall(r) })
	} else {
		r.timer.Reset(time.Until(r.deadline))
	}
}

func (s *claudeChannel) onStall(r *claudeRun) {
	s.mu.Lock()
	if s.active != r || r.stalled {
		s.mu.Unlock()
		return
	}
	if remaining := time.Until(r.deadline); remaining > 0 {
		r.timer.Reset(remaining)
		s.mu.Unlock()
		return
	}
	r.stalled = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), s.parent.requestTimeout)
	defer cancel()
	if err := s.interrupt(ctx, r); err != nil {
		return
	}
	select {
	case <-r.turn.done:
	case <-ctx.Done():
		s.failUnconfirmed(r, "Claude did not report a terminal result after interrupt")
	}
}

func (s *claudeChannel) failUnconfirmed(r *claudeRun, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != r {
		return
	}
	s.closed = true
	s.stop()
	s.finishLocked(r, OutcomeQuarantined, detail)
}

func (s *claudeChannel) consume(f claudeFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.active
	if f.Type == "system" && f.Subtype == "init" {
		if f.SessionID == "" || (s.sessionID != "" && s.sessionID != f.SessionID) {
			s.protocolFailureLocked(r, "Claude changed its process session identity")
			return
		}
		for _, tool := range f.Tools {
			if !s.allowedTool(tool) {
				s.protocolFailureLocked(r, "Claude exposed a tool outside the channel scope")
				return
			}
		}
		s.sessionID = f.SessionID
		if r != nil {
			s.resetLocked(r)
		}
		return
	}
	if f.Type == "result" && r == nil {
		s.protocolFailureLocked(nil, "Claude reported an unbound result")
		return
	}
	if f.Type == "rate_limit_event" {
		if f.SessionID == "" || s.sessionID == "" || f.SessionID == s.sessionID {
			s.consumeRateLimitLocked(r, f.RateLimit)
		}
		return
	}
	if r == nil {
		return
	}
	if f.SessionID != "" && s.sessionID != "" && f.SessionID != s.sessionID {
		s.protocolFailureLocked(r, "Claude event belongs to another session")
		return
	}
	switch f.Type {
	case "user":
		s.observeClaudeCheckResult(r, f)
		s.observeClaudeSkill(r, f)
		s.finishClaudeActivitiesLocked(r, f.Message)
		// Only a UUID replay can acknowledge the submitted correction. Tool
		// results have their own user messages and must never acknowledge it.
		if r.steer != nil && f.UUID == r.steer.id {
			r.steer.resolve(nil)
			r.steer = nil
		}
		s.resetLocked(r)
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
		s.resetLocked(r)
		var blocks []struct {
			Type, Text, Name, ID string
			Input                json.RawMessage
		}
		var message struct{ Content json.RawMessage }
		if json.Unmarshal(f.Message, &message) == nil && json.Unmarshal(message.Content, &blocks) == nil {
			// A text-only assistant message cannot be distinguished from the
			// final reply. A permitted tool-use block proves this message is
			// intermediate. Validate all tools before surfacing any prose.
			intermediate, structured := false, false
			for _, block := range blocks {
				if block.Type == "tool_use" {
					if !s.allowedTool(block.Name) {
						s.protocolFailureLocked(r, "Claude requested a tool outside the channel scope")
						return
					}
					if block.Name == "StructuredOutput" {
						structured = true
					} else {
						intermediate = true
					}
				}
			}
			for _, block := range blocks {
				if s.active != r {
					return
				}
				switch block.Type {
				case "text":
					if block.Text != "" {
						s.claudeWorkingLocked(r)
					}
					if intermediate && !structured && strings.TrimSpace(block.Text) != "" {
						s.emitLocked(r, Event{Kind: EventProgress, Text: block.Text})
					}
				case "tool_use":
					if block.Name == "Bash" {
						s.observeClaudeCheckStart(r, block.ID, block.Input)
					}
					s.startClaudeActivityLocked(r, block.ID, block.Name, block.Input)
					if block.Name == "Read" {
						s.trackSkillRead(r, block.ID, block.Input)
					}
					if block.Name == "Edit" || block.Name == "Write" {
						s.emitLocked(r, Event{Kind: EventFile, ItemID: block.ID})
					}
				}
			}
		}
	case "stream_event":
		var event struct{ Type string }
		if json.Unmarshal(f.Event, &event) != nil || event.Type == "" {
			s.protocolFailureLocked(r, "Claude returned an invalid partial message event")
			return
		}
		s.resetLocked(r)
		if event.Type == "message_start" {
			s.claudeWorkingLocked(r)
		}

	case "control_request":
		s.protocolFailureLocked(r, "Claude requested an unsupported approval or control operation")
	case "result":
		s.resultLocked(r, f)
	}
}

func (s *claudeChannel) consumeRateLimitLocked(r *claudeRun, raw json.RawMessage) {
	var rate struct{ Status, RateLimitType, ErrorCode string }
	if json.Unmarshal(raw, &rate) != nil {
		return
	}
	switch rate.Status {
	case "allowed", "allowed_warning", "rejected", "blocked":
	default:
		return
	}
	bucket := rate.RateLimitType
	if (rate.Status == "rejected" || rate.Status == "blocked") && bucket == "" && rate.ErrorCode == "credits_required" {
		bucket = "credits_required"
	}
	switch bucket {
	case "five_hour", "seven_day", "credits_required":
		s.parent.mu.Lock()
		if s.parent.accountLimits == nil {
			s.parent.accountLimits = make(map[string]ClaudeRateObservation)
		}
		s.parent.accountLimits[bucket] = ClaudeRateObservation{RateLimits: raw, ObservedAt: time.Now()}
		s.parent.mu.Unlock()
	}
	if r == nil {
		return
	}
	switch rate.Status {
	case "rejected", "blocked":
		r.limited = true
		s.emitLocked(r, Event{Kind: EventLimit, Data: raw})
	case "allowed", "allowed_warning":
		s.emitLocked(r, Event{Kind: EventUsage, Data: raw})
	}
}

func (s *claudeChannel) allowedTool(tool string) bool {
	if s.opts.NoTools {
		return tool == "StructuredOutput"
	}
	switch tool {
	case "Read", "Glob", "Grep", "StructuredOutput":
		return true
	case "Edit", "Write":
		return s.opts.WritableRoot != ""
	case "Bash":
		return s.opts.workerNetworkEnabled()
	case "WebSearch", "WebFetch":
		return s.opts.nativeWebEnabled()
	default:
		name, ok := strings.CutPrefix(tool, "mcp__"+mcpProxyName+"__")
		return s.opts.MCPProxy != nil && ok && name != ""
	}
}

func (s *claudeChannel) protocolFailureLocked(r *claudeRun, detail string) {
	s.closed = true
	s.stop()
	if r != nil {
		s.finishLocked(r, OutcomeQuarantined, detail)
	}
}

func (s *claudeChannel) resultLocked(r *claudeRun, f claudeFrame) {
	if r.steer != nil {
		s.protocolFailureLocked(r, "Claude completed before acknowledging the steering message")
		return
	}
	if s.sessionID == "" {
		s.protocolFailureLocked(r, "Claude returned a result before identifying its session")
		return
	}
	if len(f.Usage) > 0 && string(f.Usage) != "null" {
		s.emitLocked(r, Event{Kind: EventUsage, Data: f.Usage})
	}
	if s.active != r {
		return
	}
	switch {
	case r.limited && (f.IsError == nil || *f.IsError || f.Subtype != "success"):
		s.finishLocked(r, OutcomeLimited, "Claude reported a blocking usage limit")
	case r.stalled:
		s.finishLocked(r, OutcomeStalled, "")
	case r.interrupted && (f.TerminalReason == "aborted_streaming" || f.TerminalReason == "interrupted"):
		s.finishLocked(r, OutcomeInterrupted, "")
	case f.IsError == nil || *f.IsError || f.Subtype != "success":
		s.finishLocked(r, OutcomeFailed, "Claude reported an unsuccessful terminal result")
	default:
		if s.opts.MCPProxy.contains(string(f.StructuredOutput)) {
			s.finishLocked(r, OutcomeFailed, "Claude returned protected MCP authorization")
			return
		}
		if err := (&wire{}).validate(s.schema, string(f.StructuredOutput)); err != nil {
			s.finishLocked(r, OutcomeFailed, err.Error())
			return
		}
		s.emitLocked(r, Event{Kind: EventFinal, Data: f.StructuredOutput})
		if s.active == r {
			s.finishLocked(r, OutcomeCompleted, "")
		}
	}
}

func (s *claudeChannel) decorate(r *claudeRun, event Event) Event {
	event.RunID, event.ThreadID, event.TurnID, event.Generation = r.run, fmt.Sprintf("claude-channel-%d", s.generation), r.id, s.generation
	return s.opts.MCPProxy.safeEvent(event)
}

func (s *claudeChannel) emitLocked(r *claudeRun, event Event) {
	if s.active != r {
		return
	}
	if len(r.events) >= cap(r.events)-1 {
		s.protocolFailureLocked(r, "Claude runner event queue is full")
		return
	}
	r.events <- s.decorate(r, event)
}

func (s *claudeChannel) finishLocked(r *claudeRun, outcome, detail string) {
	if s.active != r {
		return
	}
	if s.plannedScript != nil {
		switch outcome {
		case OutcomeInterrupted, OutcomeStalled, OutcomeDisconnected, OutcomeQuarantined:
			s.plannedScript.revoked = true
		}
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	for _, ack := range []*claudeAck{r.steer, r.control} {
		if ack != nil {
			ack.resolve(ErrTurnEnded)
		}
	}

	r.events <- s.decorate(r, Event{Kind: EventEnd, Outcome: outcome, Text: detail, SkillReads: r.skillReads.evidence()})
	close(r.events)
	close(r.turn.done)
	s.active = nil
}
