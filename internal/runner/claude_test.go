package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newClaudeFixture(t *testing.T, stall time.Duration) *Claude {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCHAT_CLAUDE_FIXTURE_BINARY", executable)
	path := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
 printf '2.1.353 (Claude Code)\n'
 exit 0
fi
if [ "$1" = "--help" ]; then
 printf '%s\n' '--restricted --strict-mcp-config --mcp-config --setting-sources --settings --input-format --output-format --replay-user-messages --json-schema --no-session-persistence --permission-mode --permission-prompts --tools --allowed-tools --add-dir --append-system-prompt --no-chrome --disable-slash-commands'
 exit 0
fi
case " $* " in
 *' --no-session-persistence --restricted --strict-mcp-config '* ) ;;
 *) exit 82 ;;
esac
case " $* " in
 *' --tools  --json-schema '* ) export AGENTCHAT_CLAUDE_FIXTURE_NO_TOOLS=1 ;;
esac
[ "$CLAUDE_CODE_DISABLE_AUTO_MEMORY" = 1 ] || exit 83
export AGENTCHAT_CLAUDE_FIXTURE=1
exec "$AGENTCHAT_CLAUDE_FIXTURE_BINARY" -test.run '^TestClaudeFixtureProcess$'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c, err := NewClaude(t.Context(), Config{Executable: path, RequestTimeout: 2 * time.Second, StallTimeout: stall})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestClaudeFixtureProcess(t *testing.T) {
	if os.Getenv("AGENTCHAT_CLAUDE_FIXTURE") != "1" {
		return
	}
	input := bufio.NewScanner(os.Stdin)
	writer := json.NewEncoder(os.Stdout)
	send := func(fields map[string]any) {
		if writer.Encode(fields) != nil {
			os.Exit(91)
		}
	}
	session := fmt.Sprintf("fixture-%d", os.Getpid())
	tools := []string{"Read", "Grep", "Glob", "StructuredOutput"}
	if os.Getenv("AGENTCHAT_CLAUDE_FIXTURE_NO_TOOLS") == "1" {
		tools = []string{"StructuredOutput"}
	}
	send(map[string]any{"type": "system", "subtype": "status", "event": "synthetic startup notification", "session_id": session})
	send(map[string]any{"type": "system", "subtype": "init", "session_id": session, "tools": tools})
	held := false
	for input.Scan() {
		var msg struct {
			Type, UUID string
			RequestID  string `json:"request_id"`
			Message    struct{ Content string }
			Request    struct{ Subtype string }
		}
		if json.Unmarshal(input.Bytes(), &msg) != nil {
			os.Exit(92)
		}
		result := func(subtype string, isError bool, extra map[string]any) {
			extra["type"], extra["subtype"], extra["session_id"], extra["is_error"] = "result", subtype, session, isError
			send(extra)
		}
		switch {
		case msg.Type == "control_request" && msg.Request.Subtype == "interrupt":
			send(map[string]any{"type": "control_response", "response": map[string]string{"subtype": "success", "request_id": msg.RequestID}})
			held = false
			result("error_during_execution", true, map[string]any{"terminal_reason": "aborted_streaming"})
		case msg.Type == "user":
			send(map[string]any{"type": "user", "uuid": msg.UUID, "session_id": session})
			input := msg.Message.Content
			switch {
			case input == "hold":
				held = true
			case input == "limit":
				for _, rate := range []map[string]string{
					{"status": "allowed_warning", "rateLimitType": "five_hour"},
					{"status": "allowed", "rateLimitType": "seven_day"},
					{"status": "blocked", "rateLimitType": "seven_day_sonnet"},
				} {
					send(map[string]any{"type": "rate_limit_event", "rate_limit_info": rate})
				}
				result("success", true, map[string]any{})
			case input == "progress":
				assistant := func(content ...map[string]any) {
					send(map[string]any{"type": "assistant", "message": map[string]any{"content": content}})
				}
				assistant(map[string]any{"type": "text", "text": "This may be the final reply."})
				assistant(map[string]any{"type": "thinking", "thinking": "private reasoning"},
					map[string]any{"type": "text", "text": "I found the cause."},
					map[string]any{"type": "tool_use", "name": "Read", "id": "read", "input": map[string]string{"file_path": "/private/private-path.txt"}})
				assistant(map[string]any{"type": "text", "text": "I am about to return the result."},
					map[string]any{"type": "tool_use", "name": "StructuredOutput", "id": "result"})
				result("success", false, map[string]any{"structured_output": map[string]string{"echo": input}})
			case input == "activity":
				send(map[string]any{"type": "stream_event", "session_id": session, "event": map[string]string{"type": "message_start"}})
				send(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{
					{"type": "tool_use", "name": "Read", "id": "inside", "input": map[string]string{"file_path": "src/main.go"}},
					{"type": "tool_use", "name": "Read", "id": "outside", "input": map[string]string{"file_path": "/private/private-path.txt"}},
				}}})
				send(map[string]any{"type": "user", "message": map[string]any{"content": []map[string]string{
					{"type": "tool_result", "tool_use_id": "unmatched", "content": "private output"},
					{"type": "tool_result", "tool_use_id": "inside", "content": "private output"},
					{"type": "tool_result", "tool_use_id": "outside", "content": "private output"},
				}}})
				result("success", false, map[string]any{"structured_output": map[string]string{"echo": input}})
			case input == "invalid":
				result("success", false, map[string]any{"structured_output": map[string]any{"echo": 42}})
			case input == "forbidden":
				send(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]string{{"type": "tool_use", "name": "Bash"}}}})
			default:
				if held {
					held = false
				}
				result("success", false, map[string]any{"structured_output": map[string]string{"echo": input}, "usage": map[string]int{"input_tokens": 10}})
			}
		default:
			os.Exit(93)
		}
	}
	os.Exit(0)
}

func TestClaudeChannelLifecycle(t *testing.T) {
	c := newClaudeFixture(t, 5*time.Second)
	channel, err := c.Open(t.Context(), SessionOptions{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	first := collect(t, startTurn(t, channel, "first", "original"), OutcomeCompleted)
	if first[1].Kind != EventUsage || first[2].Kind != EventFinal {
		t.Fatalf("unexpected events: %+v", first)
	}
	held := startTurn(t, channel, "second", "hold")
	if err := held.Steer(t.Context(), "corrected"); err != nil {
		t.Fatal(err)
	}
	second := collect(t, held, OutcomeCompleted)
	if string(second[2].Data) != `{"echo":"corrected"}` || first[0].ThreadID != second[0].ThreadID {
		t.Fatalf("steer or warm channel failed: %+v", second)
	}
	interrupted := startTurn(t, channel, "third", "hold")
	if err := interrupted.Interrupt(t.Context()); err != nil && !errors.Is(err, ErrTurnEnded) {
		t.Fatal(err)
	}
	collect(t, interrupted, OutcomeInterrupted)
	if _, err := channel.Start(t.Context(), TurnOptions{RunID: "changed", Input: "input", Schema: []byte(`{"type":"object"}`)}); !errors.Is(err, ErrTurnNotDispatched) ||
		!strings.Contains(err.Error(), "schema changed") {
		t.Fatalf("changed schema not rejected: %v", err)
	}
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeFailuresAndStall(t *testing.T) {
	c := newClaudeFixture(t, 150*time.Millisecond)
	channel, err := c.Open(t.Context(), SessionOptions{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, startTurn(t, channel, "limited", "limit"), OutcomeLimited)
	observed := c.AccountRateLimits()
	if len(observed) != 2 || !strings.Contains(string(observed[0].RateLimits), "five_hour") ||
		!strings.Contains(string(observed[1].RateLimits), "seven_day") {
		t.Fatal("scoped hard rejection replaced an account-wide window")
	}
	collect(t, startTurn(t, channel, "invalid", "invalid"), OutcomeFailed)
	collect(t, startTurn(t, channel, "stalled", "hold"), OutcomeStalled)
	collect(t, startTurn(t, channel, "forbidden", "forbidden"), OutcomeQuarantined)
	if _, err := channel.Start(t.Context(), TurnOptions{RunID: "after", Input: "input", Schema: []byte(echoSchema)}); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("unsafe channel reused: %v", err)
	}
}

func TestClaudeActivityUsesBoundToolResultsAndSanitizedPaths(t *testing.T) {
	c := newClaudeFixture(t, time.Second)
	channel, err := c.Open(t.Context(), SessionOptions{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	events := collect(t, startTurn(t, channel, "activity", "activity"), OutcomeCompleted)
	var got []Activity
	for _, event := range events {
		if event.Kind != EventActivity {
			continue
		}
		if event.Activity == nil || event.Text != "" || len(event.Data) != 0 {
			t.Fatal("activity included provider payload")
		}
		got = append(got, *event.Activity)
	}
	want := []Activity{
		{Kind: "working", Label: "Working", Active: true},
		{Kind: "working", Label: "Working"},
		{Kind: "reading", Label: "Reading files", Path: "src/main.go", Active: true},
		{Kind: "reading", Label: "Reading files", Active: true},
		{Kind: "reading", Label: "Reading files", Path: "src/main.go"},
		{Kind: "reading", Label: "Reading files"},
	}
	if len(got) != len(want) {
		t.Fatalf("activity = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("activity = %+v, want %+v", got, want)
		}
	}
}

func TestClaudeWriteCapabilityRequiresMatchingReceipt(t *testing.T) {
	fixture := newClaudeFixture(t, time.Second)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	capability := Config{Executable: fixture.executable, ClaudeCapabilityDir: dir}
	candidate, err := NewClaude(t.Context(), capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = candidate.Close() })
	work := t.TempDir()
	if _, err := candidate.Open(t.Context(), SessionOptions{CWD: work, WritableRoot: work}); err == nil {
		t.Fatal("allowed write scope before proof")
	}
	if err := candidate.saveWriteReceipt(); err != nil {
		t.Fatal(err)
	}
	verified, err := NewClaude(t.Context(), capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = verified.Close() })
	if !verified.WritesVerified() {
		t.Fatal("matching receipt was ignored")
	}
	if err := os.WriteFile(filepath.Join(dir, claudeReceiptName), []byte(`{"version":"2.1.353 (Claude Code)","fingerprint":"mismatched","policy":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	mismatched, err := NewClaude(t.Context(), capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mismatched.Close() })
	if mismatched.WritesVerified() {
		t.Fatal("mismatched executable receipt enabled writes")
	}
}
