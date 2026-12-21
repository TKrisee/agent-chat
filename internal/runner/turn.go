package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Turn struct {
	check                             checkWindow
	steerAdapter                      func(context.Context, string) error
	interruptAdapter                  func(context.Context) error
	startedAt                         time.Time
	toolStarts                        map[string]time.Time
	activities                        map[string]Activity
	retry                             bool
	completedCommands                 int
	benchmarkUsage                    *benchmarkTokenUsage
	Events                            <-chan Event
	events                            chan Event
	done                              chan struct{}
	started                           chan struct{}
	session                           *session
	run, id, final                    string
	schema                            []byte
	early                             []frame
	timer                             *time.Timer
	deadline                          time.Time
	ready, finished, stalled, limited bool
	skillReads                        skillReads
	toolFreeViolation                 bool
	imageTransferFailed               bool
	imageStarts, imageSeen            map[string]bool
	generatedImages                   []string
	imageDigests                      map[string][32]byte
}

func (t *Turn) awaitStarted(ctx context.Context) error {
	select {
	case <-t.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.session.c.w.dead:
		return ErrDisconnected
	}
}

func (t *Turn) quarantine(reason string) {
	t.session.c.mu.Lock()
	defer t.session.c.mu.Unlock()
	t.quarantineLocked(reason)
}

func (t *Turn) quarantineLocked(reason string) {
	if t.finished {
		return
	}
	t.session.closed = true
	delete(t.session.c.sessions, t.session.id)
	t.finishLocked(OutcomeQuarantined, reason)
}

func (t *Turn) Steer(ctx context.Context, input string) error {
	if t.steerAdapter != nil {
		return t.steerAdapter(ctx, input)
	}
	if input == "" {
		return errors.New("steering input is required")
	}
	c := t.session.c
	c.mu.Lock()
	active := !t.finished && t.ready && !t.stalled && !t.session.closed
	c.mu.Unlock()
	if !active {
		return ErrTurnEnded
	}
	result, err := c.w.request(ctx, "turn/steer", map[string]any{
		"threadId": t.session.id, "expectedTurnId": t.id, "input": turnInput(input),
	})
	if err != nil {
		return err
	}
	var steered resultIDs
	if err := json.Unmarshal([]byte(result), &steered); err != nil {
		return err
	}
	if steered.TurnID != t.id {
		return errors.New("Codex acknowledged steering for a different turn")
	}
	return nil
}

func (t *Turn) Interrupt(ctx context.Context) error {
	if t.interruptAdapter != nil {
		return t.interruptAdapter(ctx)
	}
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
	if f.method == "account/rateLimits/updated" {
		for _, s := range c.sessions {
			if s.active != nil && s.active.ready {
				s.active.emitLocked(Event{Kind: EventUsage, Data: []byte(f.params)})
			}
		}
		return
	}
	s := c.sessions[f.thread]
	if s == nil || s.active == nil {
		return
	}
	t := s.active
	if !t.startedAt.IsZero() && f.kind == "commandExecution" {
		f.benchmarkAt = time.Now()
	}
	if !t.ready {
		if len(t.early) == cap(t.events)-2 {
			t.quarantineLocked("too many notifications before turn start acknowledgement")
			return
		}
		t.early = append(t.early, f)
		return
	}
	t.handleLocked(f)
}

func (t *Turn) resetLocked() {
	if t.stalled || t.finished {
		return
	}
	t.deadline = t.check.idleDeadline(time.Now().Add(t.session.c.stall))
	if t.timer == nil {
		t.timer = time.AfterFunc(time.Until(t.deadline), t.onStall)
	} else {
		t.timer.Reset(time.Until(t.deadline))
	}
}

func (t *Turn) onStall() {
	c := t.session.c
	c.mu.Lock()
	if t.finished || t.stalled {
		c.mu.Unlock()
		return
	}
	if remaining := time.Until(t.deadline); remaining > 0 {
		t.timer.Reset(remaining)
		c.mu.Unlock()
		return
	}
	t.stalled = true
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), c.w.timeout)
	defer cancel()
	if err := t.Interrupt(ctx); err != nil {
		if !errors.Is(err, ErrTurnEnded) {
			t.quarantine("stalled turn interruption was not acknowledged: " + err.Error())
		}
		return
	}
	select {
	case <-t.done:
	case <-c.w.dead:
	case <-ctx.Done():
		t.quarantine("stalled turn did not report a terminal event after interruption")
	}
}

func (t *Turn) decorate(event Event) Event {
	event.RunID = t.run
	event.ThreadID = t.session.id
	event.TurnID = t.id
	event.Generation = t.session.c.generation
	return t.session.opt.MCPProxy.safeEvent(event)
}

func (t *Turn) emitLocked(event Event) {
	if t.finished {
		return
	}
	if len(t.events) >= cap(t.events)-1 {
		t.quarantineLocked("runner event queue is full")
		return
	}
	t.events <- t.decorate(event)
}

func (t *Turn) finishLocked(outcome, detail string) {
	if t.finished {
		return
	}
	if outcome != OutcomeQuarantined && outcome != OutcomeDisconnected {
		if err := t.session.scratch.remove(); err != nil {
			outcome = OutcomeQuarantined
			detail = "could not remove private worker scratch: " + err.Error()
			t.session.closed = true
			delete(t.session.c.sessions, t.session.id)
		}
	}
	if t.session.c.benchmarkTimings && !t.startedAt.IsZero() {
		for _, began := range t.toolStarts {
			logBenchmark("tool", "command-interrupted", time.Since(began).Milliseconds())
		}
		t.toolStarts = nil
		reason := "initial"
		if t.retry {
			reason = "retry"
		}
		role := t.session.opt.Role
		logBenchmark(role, reason, time.Since(t.startedAt).Milliseconds())
		logBenchmarkCount(role, "commands-completed", int64(t.completedCommands))
		if t.benchmarkUsage != nil {
			t.benchmarkUsage.report(role)
		}
	}
	t.finished = true
	if !t.ready {
		close(t.started)
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.session.active = nil
	if t.stalled && (outcome == OutcomeCompleted || outcome == OutcomeInterrupted || outcome == OutcomeFailed) {
		outcome = OutcomeStalled
	}
	t.events <- t.decorate(Event{Kind: EventEnd, Outcome: outcome, Text: detail, SkillReads: t.skillReads.evidence(), GeneratedImages: t.generatedImages, GeneratedImageDigests: t.imageDigests})
	close(t.events)
	close(t.done)
}

func (t *Turn) handleLocked(f frame) {
	if t.finished || f.turn != t.id {
		return
	}
	t.resetLocked()
	unauthorizedTool := t.session.opt.NoTools || (f.kind == "imageGeneration" && t.session.images == nil) || (f.kind == "webSearch" && !t.session.opt.nativeWebEnabled()) ||
		(f.kind == "mcpToolCall" && (t.session.opt.MCPProxy == nil || f.mcpServer != mcpProxyName))
	if unauthorizedTool && (f.method == "item/started" || f.method == "item/completed") {
		switch f.kind {
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch", "collabAgentToolCall", "imageGeneration":
			if !t.toolFreeViolation {
				t.toolFreeViolation = true
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), t.session.c.w.timeout)
					defer cancel()
					if err := t.Interrupt(ctx); err != nil && !errors.Is(err, ErrTurnEnded) {
						t.quarantine("out-of-scope tool interruption was not acknowledged")
					}
				}()
			}
			return
		}
	}
	if f.kind == "imageGeneration" {
		t.observeImage(f)
	}
	t.observeCodexActivity(f)
	event := Event{ItemID: f.item}
	switch f.method {
	case "item/started", "item/completed":
		switch f.kind {
		case "agentMessage":
			if f.method != "item/completed" {
				return
			}
			if f.phase == "final_answer" {
				t.final = f.message
				return
			}
			if f.phase != "commentary" || strings.TrimSpace(f.message) == "" {
				return
			}
			event.Kind, event.Text = EventProgress, f.message
		case "commandExecution":
			t.observeCodexSkill(f)
			if t.session.c.benchmarkTimings && !t.startedAt.IsZero() {
				t.observeCommand(f)
			}
			event.Kind, event.Text = EventCommand, f.command
			event.Command = observeCodexCommand(f, t.session.opt.WritableRoot)
			if t.check.observe(f.item, f.method == "item/completed", event.Command) {
				t.resetLocked()
			}
			if value, err := strconv.Atoi(f.exit); err == nil {
				event.ExitCode = &value
			}
			event.Data = []byte(f.params)
		case "fileChange":
			event.Kind, event.Data = EventFile, []byte(f.params)
		default:
			return
		}
	case "turn/plan/updated", "item/plan/delta":
		event.Kind, event.Data = EventPlan, []byte(f.params)
	case "turn/diff/updated":
		event.Kind, event.Data = EventDiff, []byte(f.params)
	case "thread/tokenUsage/updated":
		if t.session.c.benchmarkTimings && !t.startedAt.IsZero() {
			t.observeBenchmarkUsage(f)
		}
		event.Kind, event.Data = EventUsage, []byte(f.params)
	case "error", "turn/completed":
		if f.method == "error" && !t.startedAt.IsZero() {
			reason := "terminal"
			if f.willRetry {
				reason = "retrying"
			}
			logBenchmark("provider-error", reason, 0)
		}
		if !t.limited && !f.willRetry && f.status != "completed" && isLimit(f.detail) {
			t.limited = true
			t.emitLocked(Event{Kind: EventLimit, Data: []byte(f.detail)})
		}
		if f.method == "error" {
			return
		}
		switch {
		case t.toolFreeViolation:
			t.finishLocked(OutcomeFailed, "turn attempted a tool outside its assigned scope")
		case t.limited && f.status != "completed":
			t.finishLocked(OutcomeLimited, f.detail)
		case t.stalled:
			t.finishLocked(OutcomeStalled, "")
		case f.status == "interrupted":
			t.finishLocked(OutcomeInterrupted, "")
		case f.status != "completed":
			t.finishLocked(OutcomeFailed, f.detail)
		case t.imageTransferFailed:
			t.finishLocked(OutcomeFailed, ErrImageArtifact.Error())
		default:
			if t.session.opt.MCPProxy.contains(t.final) {
				t.finishLocked(OutcomeFailed, "Codex returned protected MCP authorization")
			} else if err := t.session.c.w.validate(t.schema, t.final); err != nil {
				t.finishLocked(OutcomeFailed, err.Error())
			} else {
				t.emitLocked(Event{Kind: EventFinal, Data: []byte(t.final)})
				t.finishLocked(OutcomeCompleted, "")
			}
		}
		return
	default:
		return
	}
	t.emitLocked(event)
}

func logBenchmark(stage, reason string, elapsed int64) {
	fmt.Fprintf(os.Stderr, "agentchat-benchmark stage=%s reason=%s elapsed_ms=%d\n", stage, reason, elapsed)
}

type benchmarkTokenUsage struct {
	InputTokens       *int64
	CachedInputTokens *int64
	OutputTokens      *int64
}

func (t *Turn) observeBenchmarkUsage(f frame) {
	if f.turn == "" || f.turn != t.id {
		return
	}
	var params struct {
		TokenUsage struct {
			Last *benchmarkTokenUsage
		}
	}
	if json.Unmarshal([]byte(f.params), &params) == nil && params.TokenUsage.Last != nil {
		t.benchmarkUsage = params.TokenUsage.Last
	}
}

func (u benchmarkTokenUsage) report(role string) {
	for _, metric := range []struct {
		name  string
		value *int64
	}{
		{"last-input-tokens", u.InputTokens},
		{"last-cached-input-tokens", u.CachedInputTokens},
		{"last-output-tokens", u.OutputTokens},
	} {
		if metric.value != nil && *metric.value >= 0 {
			logBenchmarkCount(role, metric.name, *metric.value)
		}
	}
}

func logBenchmarkCount(role, metric string, value int64) {
	fmt.Fprintf(os.Stderr, "agentchat-benchmark role=%s metric=%s count=%d\n", role, metric, value)
}

func (t *Turn) observeCommand(f frame) {
	if f.method == "item/started" {
		if f.item != "" {
			if t.toolStarts == nil {
				t.toolStarts = make(map[string]time.Time)
			}
			if _, exists := t.toolStarts[f.item]; !exists {
				t.toolStarts[f.item] = f.benchmarkAt
			}
		}
		return
	}
	began, matched := t.toolStarts[f.item]
	if !matched {
		return
	}
	t.completedCommands++
	delete(t.toolStarts, f.item)
	elapsed := int64(0)
	if !began.IsZero() && !f.benchmarkAt.Before(began) {
		elapsed = f.benchmarkAt.Sub(began).Milliseconds()
	}
	var metadata struct {
		Item struct {
			Status     string
			DurationMS *int64
		}
	}
	_ = json.Unmarshal([]byte(f.params), &metadata)
	if duration := metadata.Item.DurationMS; duration != nil && *duration >= 0 {
		elapsed = *duration
	}
	reason := "command-unknown"
	switch {
	case metadata.Item.Status == "failed" || metadata.Item.Status == "declined":
		reason = "command-failed"
	case f.exit == "0":
		reason = "command-ok"
	case f.exit != "":
		reason = "command-failed"
	}
	logBenchmark("tool", reason, elapsed)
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
