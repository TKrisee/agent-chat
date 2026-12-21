package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const maxFrame = 4 << 20

var ErrDisconnected = errors.New("Codex app-server disconnected")

type wire struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	writeMu  sync.Mutex
	mu       sync.Mutex
	pending  map[string]chan frame
	dead     chan struct{}
	exited   chan struct{}
	stopOnce sync.Once
	next     atomic.Uint64
	timeout  time.Duration
}

type frame struct {
	id, rawID, method, result, failure, params                              string
	thread, turn, status, item, kind, phase, message, command, exit, detail string
	mcpServer                                                               string
	willRetry                                                               bool
	benchmarkAt                                                             time.Time
}

func decodeFrame(data []byte) (frame, error) {
	var envelope struct {
		ID, Result, Error, Params json.RawMessage
		Method                    string
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return frame{}, err
	}
	f := frame{
		method: envelope.Method, result: string(envelope.Result), failure: nonNull(envelope.Error),
		params: string(envelope.Params), rawID: nonNull(envelope.ID),
	}
	if f.rawID != "" {
		if f.method != "" {
			f.id = f.rawID
		} else {
			var id uint64
			if err := json.Unmarshal(envelope.ID, &id); err != nil {
				return frame{}, err
			}
			f.id = strconv.FormatUint(id, 10)
		}
		return f, nil
	}
	switch f.method {
	case "turn/started", "turn/completed", "item/started", "item/completed",
		"item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/summaryPartAdded", "item/reasoning/textDelta", "item/mcpToolCall/progress", "item/commandExecution/outputDelta", "item/fileChange/outputDelta",
		"turn/plan/updated", "item/plan/delta", "turn/diff/updated", "thread/tokenUsage/updated", "error":
	default:
		return f, nil
	}
	if len(envelope.Params) == 0 {
		return f, nil
	}
	var params struct {
		ThreadID, TurnID string
		WillRetry        bool
		Error            json.RawMessage
		Turn             struct {
			ID, Status string
			Error      json.RawMessage
		}
		Item struct {
			ID, Type, Phase, Text, Command string
			Server                         string
			ExitCode                       *int
		}
	}
	if err := json.Unmarshal(envelope.Params, &params); err != nil {
		return frame{}, err
	}
	f.thread, f.turn, f.willRetry = params.ThreadID, params.TurnID, params.WillRetry
	if f.turn == "" {
		f.turn = params.Turn.ID
	}
	f.status, f.detail = params.Turn.Status, nonNull(params.Turn.Error)
	if f.detail == "" {
		f.detail = nonNull(params.Error)
	}
	f.item, f.kind, f.phase = params.Item.ID, params.Item.Type, params.Item.Phase
	f.message, f.command = params.Item.Text, params.Item.Command
	f.mcpServer = params.Item.Server
	if params.Item.ExitCode != nil {
		f.exit = strconv.Itoa(*params.Item.ExitCode)
	}
	return f, nil
}

func nonNull(value json.RawMessage) string {
	if string(value) == "null" {
		return ""
	}
	return string(value)
}

func (w *wire) send(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) >= maxFrame {
		return errors.New("Codex message is too large")
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_, err = w.stdin.Write(append(data, '\n'))
	if err != nil {
		w.stop()
	}
	return err
}

func (w *wire) request(ctx context.Context, method string, params any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id := w.next.Add(1)
	key := strconv.FormatUint(id, 10)
	reply := make(chan frame, 1)
	w.mu.Lock()
	w.pending[key] = reply
	w.mu.Unlock()
	defer func() { w.mu.Lock(); delete(w.pending, key); w.mu.Unlock() }()
	sent := make(chan error, 1)
	go func() { sent <- w.send(map[string]any{"id": id, "method": method, "params": params}) }()
	select {
	case err := <-sent:
		if err != nil {
			return "", err
		}
	case <-ctx.Done():
		w.stop()
		return "", ctx.Err()
	case <-w.dead:
		return "", ErrDisconnected
	}
	select {
	case f := <-reply:
		if f.failure != "" {
			return "", &providerError{method, f.failure}
		}
		return f.result, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-w.dead:
		return "", ErrDisconnected
	}
}

type providerError struct{ method, detail string }

func (e *providerError) Error() string { return "Codex " + e.method + ": " + e.detail }

func (w *wire) stop() {
	w.stopOnce.Do(func() {
		close(w.dead)
		_ = w.stdin.Close()
		_ = w.cmd.Process.Kill()
		_ = w.stdout.Close()
	})
}

func (w *wire) read(stdout io.Reader, notify func(frame)) {
	defer w.stop()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	for scanner.Scan() {
		f, err := decodeFrame(scanner.Bytes())
		if err != nil {
			return
		}
		if f.method != "" && f.id != "" {
			w.reject(f)
		} else if f.id != "" {
			w.mu.Lock()
			reply := w.pending[f.id]
			w.mu.Unlock()
			if reply != nil {
				select {
				case reply <- f:
				default:
				}
			}
		} else {
			notify(f)
		}
	}
}

func (w *wire) reject(f frame) {
	// Preserve the provider's request ID and its wire type.
	msg := map[string]any{"id": json.RawMessage(f.rawID)}
	switch f.method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		msg["result"] = map[string]any{"decision": "decline"}
	case "item/permissions/requestApproval":
		msg["result"] = map[string]any{"permissions": map[string]any{}, "scope": "turn"}
	default:
		msg["error"] = map[string]any{"code": -32601, "message": "Unsupported server request"}
	}
	done := make(chan error, 1)
	go func() { done <- w.send(msg) }()
	select {
	case <-done:
	case <-time.After(w.timeout):
		w.stop()
	case <-w.dead:
	}
}
