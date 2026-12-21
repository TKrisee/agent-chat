package runner

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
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
	image                                                                   imageItem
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
		method: envelope.Method, failure: nonNull(envelope.Error),
		rawID: nonNull(envelope.ID),
	}
	if f.rawID != "" {
		if len(data) >= maxFrame {
			return frame{}, errors.New("oversized Codex RPC frame")
		}
		f.params = string(envelope.Params)
		f.result = string(envelope.Result)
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
		if len(data) >= maxFrame {
			return frame{}, errors.New("oversized Codex RPC frame")
		}
		f.params = string(envelope.Params)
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
	if params.Item.Type == "imageGeneration" && (f.method == "item/started" || f.method == "item/completed") {
		if len(data) >= maxImageFrame {
			return frame{}, errors.New("oversized Codex image frame")
		}
		f.image = decodeImageItem(envelope.Params)
	} else {
		if len(data) >= maxFrame {
			return frame{}, errors.New("oversized Codex RPC frame")
		}
		f.params = string(envelope.Params)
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
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		data, err := readCodexFrame(reader)
		if err != nil {
			return
		}
		f, err := decodeFrame(data)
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

// Grow a buffer only for a long line and release it after that frame. The
// general RPC limit is unchanged; only image notifications may use this pipe cap.
func readCodexFrame(reader *bufio.Reader) ([]byte, error) {
	part, err := reader.ReadSlice('\n')
	if err == nil || (errors.Is(err, io.EOF) && len(part) != 0) {
		return part, nil
	}
	var frame []byte
	for errors.Is(err, bufio.ErrBufferFull) {
		frame = append(frame, part...)
		part, err = reader.ReadSlice('\n')
		if len(frame)+len(part) >= maxImageFrame {
			return nil, errors.New("oversized Codex RPC frame")
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return append(frame, part...), nil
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

// Generated image payloads never enter frame.params or event logs.
func decodeImageItem(raw json.RawMessage) imageItem {
	var fields struct {
		Item struct{ Status, SavedPath, Result, FileID string }
	}
	if json.Unmarshal(raw, &fields) != nil {
		return imageItem{}
	}
	item := imageItem{status: fields.Item.Status, savedPath: fields.Item.SavedPath}
	value := strings.TrimSpace(fields.Item.Result)
	if value == "" {
		item.fileRef = fields.Item.FileID != ""
		return item
	}
	if len(value) > (maxGeneratedImage+2)/3*4 || fields.Item.FileID != "" {
		return item
	}
	hasher := sha256.New()
	pixels := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(value))
	size, err := io.Copy(hasher, io.LimitReader(pixels, maxGeneratedImage+1))
	if err == nil && size > 0 && size <= maxGeneratedImage {
		item.inline = true
		copy(item.digest[:], hasher.Sum(nil))
	}
	return item
}
