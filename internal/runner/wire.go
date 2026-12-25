package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/TKrisee/slop-machine/internal/debug"
	"github.com/TKrisee/slop-machine/internal/platform"
)

const maxFrame = 4 << 20

var ErrDisconnected = errors.New("Codex app-server disconnected")

// lineProcess is a CLI that takes JSON lines on stdin and writes JSON lines
// on stdout. Stopping it kills its whole process group.
type lineProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stop    context.CancelFunc
	dead    <-chan struct{}
	exited  chan struct{}
	writeMu sync.Mutex
	timeout time.Duration
	talk    *debug.Transcript
}

// startLineProcess starts the CLI after configure (when given) has set its
// folder, environment and error output. about says in a debug build whose
// process it is.
func startLineProcess(name string, about any, executable string, args []string, timeout time.Duration, configure func(*exec.Cmd)) (*lineProcess, error) {
	ctx, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, executable, args...)
	if configure != nil {
		configure(cmd)
	}
	group := platform.NewGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, errors.Join(err, stdin.Close())
	}
	// The reader ends on stop even when a child that left the group keeps stdout.
	cmd.Cancel = func() error { return errors.Join(group.End(), stdout.Close()) }
	cmd.WaitDelay = time.Second
	if err := group.Start(); err != nil {
		stop()
		return nil, err
	}
	return &lineProcess{cmd: cmd, stdin: stdin, stdout: stdout, stop: stop, dead: ctx.Done(), exited: make(chan struct{}), timeout: timeout,
		talk: debug.NewTranscript(name, about)}, nil
}

// serve reads stdout with read, then stops and reaps the process, runs ended
// and closes exited.
func (p *lineProcess) serve(read func(io.Reader), ended func()) {
	go func() {
		read(p.talk.Tee(p.stdout))
		p.stop()
		p.talk.Close(p.cmd.Wait())
		ended()
		close(p.exited)
	}()
}

// quit asks the process to end by itself, so that it tidies up first, and stops
// it when it doesn't in time.
func (p *lineProcess) quit(ctx context.Context) {
	if p.cmd.Process.Signal(syscall.SIGTERM) != nil {
		_ = p.stdin.Close() // Windows has no such signal
	}
	select {
	case <-p.exited:
	case <-time.After(3 * time.Second):
	case <-ctx.Done():
	}
	p.stop()
}

// writeLine writes one JSON line. A write that doesn't finish in time stops
// the process, since its input stream is then in an unknown state. A write
// to a stopped process fails at once.
func (p *lineProcess) writeLine(ctx context.Context, message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) >= maxFrame {
		return errors.New("provider message is too large")
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		p.writeMu.Lock()
		defer p.writeMu.Unlock()
		select {
		case <-p.dead:
			done <- ErrDisconnected
			return
		default:
		}
		p.talk.Sent(data)
		_, err := p.stdin.Write(append(data, '\n'))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			p.stop()
		}
		return err
	case <-ctx.Done():
		p.stop()
		return ctx.Err()
	}
}

type wire struct {
	*lineProcess
	mu      sync.Mutex
	pending map[string]chan frame
	next    atomic.Uint64
}

type frame struct {
	id, rawID, method, result, failure                       string
	thread, turn, status, item, kind, phase, message, detail string
	willRetry                                                bool
	image                                                    imageItem
}

// codexNotifications are the notifications whose params the runner reads.
var codexNotifications = []string{"turn/started", "turn/completed", "item/started", "item/completed",
	"item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/summaryPartAdded", "item/reasoning/textDelta", "item/mcpToolCall/progress", "item/commandExecution/outputDelta", "item/fileChange/outputDelta",
	"turn/plan/updated", "item/plan/delta", "turn/diff/updated", "thread/tokenUsage/updated", "error"}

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
	var params struct {
		ThreadID, TurnID string
		WillRetry        bool
		Error            json.RawMessage
		Turn             struct {
			ID, Status string
			Error      json.RawMessage
		}
		Item struct{ ID, Type, Phase, Text string }
	}
	if f.rawID == "" && len(envelope.Params) != 0 && slices.Contains(codexNotifications, f.method) {
		if err := json.Unmarshal(envelope.Params, &params); err != nil {
			return frame{}, err
		}
	}
	// Only image items may pass the RPC limit; readCodexFrame caps them.
	image := params.Item.Type == "imageGeneration" && (f.method == "item/started" || f.method == "item/completed")
	if len(data) >= maxFrame && !image {
		return frame{}, errors.New("oversized Codex RPC frame")
	}
	if f.rawID != "" {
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
	if image {
		f.image = decodeImageItem(envelope.Params)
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
	f.message = params.Item.Text
	return f, nil
}

func nonNull(value json.RawMessage) string {
	if string(value) == "null" {
		return ""
	}
	return string(value)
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
	if err := w.writeLine(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return "", err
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

func (w *wire) read(stdout io.Reader, notify func(frame)) {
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
	_ = w.writeLine(context.Background(), msg)
}

// Generated image payloads never enter a frame or event logs.
func decodeImageItem(raw json.RawMessage) imageItem {
	var fields struct {
		Item struct{ Status, SavedPath string }
	}
	_ = json.Unmarshal(raw, &fields)
	return imageItem{status: fields.Item.Status, savedPath: fields.Item.SavedPath}
}
