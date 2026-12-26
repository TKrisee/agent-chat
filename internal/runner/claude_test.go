package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/contract/schemas"
)

// Claude Code updates itself by pointing its command at the new version and
// removing the old one. The app's next channel runs the new version.
func TestClaudeRunsTheUpdatedVersionAfterAnAutoUpdate(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(dir, "claude"+exe)
	versions := filepath.Join(dir, "versions")
	old, updated := filepath.Join(versions, "old", "claude"+exe), filepath.Join(versions, "new", "claude"+exe)
	for _, path := range []string{old, updated} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(fakeClaude, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(old, command); err != nil {
		t.Fatal(err)
	}
	c := startClaude(t, command)
	if err := errors.Join(os.Remove(command), os.Symlink(updated, command), os.RemoveAll(filepath.Dir(old))); err != nil {
		t.Fatal(err)
	}
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	defer channel.Close(t.Context())
	collect(t, startTurn(t, channel, "after update"), OutcomeCompleted)
}

// claudeProcess is the stand-in Claude Code's process.
func claudeProcess(noTools bool) {
	input := bufio.NewScanner(os.Stdin)
	writer := json.NewEncoder(os.Stdout)
	send := func(fields map[string]any) {
		if writer.Encode(fields) != nil {
			os.Exit(91)
		}
	}
	session := fmt.Sprintf("fixture-%d", os.Getpid())
	tools := []string{"Read", "Grep", "Glob", "StructuredOutput"}
	if noTools {
		tools = []string{"StructuredOutput"}
	}
	send(map[string]any{"type": "system", "subtype": "status", "event": "synthetic startup notification", "session_id": session})
	send(map[string]any{"type": "system", "subtype": "init", "session_id": session, "tools": tools})
	held, hooked := false, false
	tidyUp := func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile("tidied", nil, 0o600)
		os.Exit(0)
	}
	atEnd := func() {}
	for input.Scan() {
		var msg struct {
			Type, UUID string
			RequestID  string `json:"request_id"`
			Message    struct{ Content string }
			Request    struct {
				Subtype string
				Hooks   map[string][]struct {
					IDs []string `json:"hookCallbackIds"`
				}
			}
			Response struct {
				RequestID string `json:"request_id"`
				Payload   struct {
					Output struct{ AdditionalContext string } `json:"hookSpecificOutput"`
				} `json:"response"`
			}
		}
		if json.Unmarshal(input.Bytes(), &msg) != nil {
			os.Exit(92)
		}
		result := func(subtype string, isError bool, extra map[string]any) {
			extra["type"], extra["subtype"], extra["session_id"], extra["is_error"] = "result", subtype, session, isError
			send(extra)
		}
		switch {
		case msg.Type == "control_request" && msg.Request.Subtype == "initialize":
			hooks := msg.Request.Hooks["PostToolUse"]
			hooked = len(hooks) == 1 && len(hooks[0].IDs) == 1 && hooks[0].IDs[0] == steerCallback
			send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": msg.RequestID, "response": map[string]bool{"hooks_applied": true}}})
		case msg.Type == "control_response" && msg.Response.RequestID == "inbox-hook":
			result("success", false, map[string]any{"structured_output": map[string]string{"echo": msg.Response.Payload.Output.AdditionalContext}})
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
			case input == "tidy up":
				quit := make(chan os.Signal, 1)
				signal.Notify(quit, syscall.SIGTERM)
				go func() { <-quit; tidyUp() }()
				atEnd = tidyUp
				result("success", false, map[string]any{"structured_output": map[string]string{"echo": input}})
			case strings.HasPrefix(input, "steer-"):
				// The test steers the turn, then marks it with a file in the
				// working folder; the next tool call runs the hook. With
				// steer-none the turn ends without another tool call, and with
				// steer-final its last one hands in the answer.
				for start := time.Now(); time.Since(start) < patience; time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat("steered"); err == nil {
						break
					}
				}
				if !hooked {
					os.Exit(92)
				}
				if input == "steer-none" {
					result("success", false, map[string]any{"structured_output": map[string]string{"echo": "done"}})
					continue
				}
				tool := "Read"
				if input == "steer-final" {
					tool = finalTool
				}
				send(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": "steer",
					"content": []map[string]any{{"type": "tool_use", "id": "last", "name": tool, "input": map[string]string{"file_path": "fixture.txt"}}}}})
				send(map[string]any{"type": "control_request", "request_id": "inbox-hook", "session_id": session,
					"request": map[string]any{"subtype": "hook_callback", "callback_id": steerCallback, "tool_use_id": "last",
						"input": map[string]string{"hook_event_name": "PostToolUse", "tool_name": tool}}})
			case input == "limit":
				for _, rate := range []map[string]any{
					{"status": "rejected", "rateLimitType": "five_hour"},
					{"status": "allowed", "rateLimitType": "seven_day"},
				} {
					send(map[string]any{"type": "rate_limit_event", "rate_limit_info": rate})
				}
				result("success", true, map[string]any{})
			case input == "activity":
				send(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{
					{"type": "text", "text": "Looking at the code."},
					{"type": "tool_use", "name": "Read", "id": "inside", "input": map[string]string{"file_path": "src/main.go"}},
					{"type": "tool_use", "name": "Read", "id": "outside", "input": map[string]string{"file_path": "/private/private-path.txt"}},
				}}})
				send(map[string]any{"type": "user", "message": map[string]any{"content": []map[string]string{
					{"type": "tool_result", "tool_use_id": "unmatched", "content": "private output"},
					{"type": "tool_result", "tool_use_id": "inside", "content": "private output"},
					{"type": "tool_result", "tool_use_id": "outside", "content": "private output"},
				}}})
				result("success", false, map[string]any{"structured_output": map[string]string{"echo": input}})
			case input == "crash":
				fmt.Fprintln(os.Stderr, "synthetic CLI failure")
				os.Exit(1)
			case input == "invalid":
				result("success", false, map[string]any{"structured_output": nil})
			case input == "forbidden":
				send(map[string]any{"type": "control_request", "request_id": "prompt", "session_id": session,
					"request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash"}})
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
	atEnd() // Windows has no signal, so there the input ends
	os.Exit(0)
}

func TestClaudeChannelLifecycle(t *testing.T) {
	c := startClaude(t, fakeClaude)
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	first := collect(t, startTurn(t, channel, "original"), OutcomeCompleted)
	if first[0].Kind != EventFinal {
		t.Fatalf("unexpected events: %+v", first)
	}
	interrupted := startTurn(t, channel, "hold")
	steered := make(chan error, 1)
	go func() { steered <- interrupted.Steer(t.Context(), "corrected") }()
	if err := interrupted.Interrupt(t.Context()); err != nil && !errors.Is(err, ErrTurnEnded) {
		t.Fatal(err)
	}
	collect(t, interrupted, OutcomeInterrupted)
	if err := <-steered; !errors.Is(err, ErrTurnEnded) {
		t.Fatalf("input for an interrupted turn was not handed back: %v", err)
	}
	if _, err := channel.Start(t.Context(), TurnOptions{Input: "input", Schema: []byte(`{"type":"object"}`)}); !errors.Is(err, ErrTurnNotDispatched) ||
		!strings.Contains(err.Error(), "schema changed") {
		t.Fatalf("changed schema not rejected: %v", err)
	}
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// The Lead's instructions and the form of its answer are longer than a command
// line may be on Windows.
func TestClaudeStartsWithTheLeadsLongInstructions(t *testing.T) {
	form, err := schemas.Files.ReadFile("LeadTurn.json")
	if err != nil {
		t.Fatal(err)
	}
	opts := SessionOptions{CWD: t.TempDir(), Role: "lead", DeveloperInstructions: strings.Repeat("Say \"yes\" first. ", 2000)}
	for range 10 {
		opts.ReadRoots = append(opts.ReadRoots, t.TempDir())
	}
	channel := openChannel(t, startClaude(t, fakeClaude), opts)
	defer channel.Close(t.Context())
	turn, err := channel.Start(t.Context(), TurnOptions{Input: "plan", Schema: form})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, turn, OutcomeCompleted)
}

func TestClaudeFailuresAndStall(t *testing.T) {
	c := startClaude(t, fakeClaude)
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	collect(t, startTurn(t, channel, "limit"), OutcomeLimited)
	collect(t, startTurn(t, channel, "invalid"), OutcomeFailed)
	stall := func(window time.Duration) {
		s := channel.(*claudeChannel)
		s.mu.Lock()
		defer s.mu.Unlock()
		c.stallTimeout = window
	}
	stall(shortStall)
	collect(t, startTurn(t, channel, "hold"), OutcomeStalled)
	stall(patience)
	collect(t, startTurn(t, channel, "forbidden"), OutcomeDisconnected)
	if _, err := channel.Start(t.Context(), TurnOptions{Input: "input", Schema: []byte(echoSchema)}); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("unsafe channel reused: %v", err)
	}
	// A CLI that quits mid-turn is reported with its own last words.
	crashing := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	if end := collect(t, startTurn(t, crashing, "crash"), OutcomeDisconnected); !strings.Contains(end[len(end)-1].Text, "synthetic CLI failure") {
		t.Fatalf("early exit lost the CLI's error: %+v", end)
	}
}

func TestClaudeActivityUsesBoundToolResults(t *testing.T) {
	c := startClaude(t, fakeClaude)
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	defer channel.Close(t.Context())
	events := collect(t, startTurn(t, channel, "activity"), OutcomeCompleted)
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
		{Kind: "reading", Active: true},
		{Kind: "reading", Active: true},
		{Kind: "reading"},
		{Kind: "reading"},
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

// A message for a running Claude worker or Lead turn reaches it at its next
// tool call, and Steer returns then. A turn that ends without one hands the
// message back with ErrTurnEnded.
func TestClaudeSteeringReachesRunningTurnsThroughTheHook(t *testing.T) {
	steerThenMark := func(t *testing.T, turn *Turn, work, input string) error {
		t.Helper()
		steered := make(chan error, 1)
		go func() { steered <- turn.Steer(t.Context(), input) }()
		// Steer must not return before the hook runs, which waits for the mark.
		select {
		case err := <-steered:
			t.Fatalf("Steer returned before the turn's next tool call: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if err := os.WriteFile(filepath.Join(work, "steered"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		return <-steered
	}
	c := startClaude(t, fakeClaude)
	for _, role := range []string{"worker", "lead"} {
		t.Run(role, func(t *testing.T) {
			work := t.TempDir()
			options := SessionOptions{CWD: work, Role: role}
			if role == "worker" {
				options.WritableRoot = work
			}
			channel := openChannel(t, c, options)
			defer channel.Close(t.Context())
			turn := startTurn(t, channel, "steer-hook")
			// A sender who stops waiting takes the input back.
			impatient, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer stop()
			if err := turn.Steer(impatient, "Operator message m-0"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Steer returned %v", err)
			}
			if err := steerThenMark(t, turn, work, "Operator message m-1: use the blue theme"); err != nil {
				t.Fatalf("steering was not handed over: %v", err)
			}
			events := collect(t, turn, OutcomeCompleted)
			if heard := string(events[len(events)-2].Data); !strings.Contains(heard, "Operator message m-1: use the blue theme") || strings.Contains(heard, "m-0") {
				t.Fatalf("steering did not reach the running %s turn: %+v", role, events)
			}
			// Without another tool call, or with only the one that hands in
			// the answer, the input never reaches the turn, and Steer says so
			// instead of claiming it arrived.
			for _, ending := range []string{"steer-none", "steer-final"} {
				if err := os.Remove(filepath.Join(work, "steered")); err != nil {
					t.Fatal(err)
				}
				turn = startTurn(t, channel, ending)
				if err := steerThenMark(t, turn, work, "Operator message m-2: use the red theme"); !errors.Is(err, ErrTurnEnded) {
					t.Fatalf("%s: undelivered steering was reported as %v, want ErrTurnEnded", ending, err)
				}
				collect(t, turn, OutcomeCompleted)
			}
		})
	}
}

// Claude Code deletes its own files only when it isn't cut off.
func TestClaudeTidiesUpBeforeItEnds(t *testing.T) {
	folder := t.TempDir()
	channel := openChannel(t, startClaude(t, fakeClaude), SessionOptions{CWD: folder})
	collect(t, startTurn(t, channel, "tidy up"), OutcomeCompleted)
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(folder, "tidied")); err != nil {
		t.Fatal(err)
	}
}

// The next worker in a folder goes on with the session of the one before, until
// the folder is dropped. Nobody else's session is touched.
func TestClaudeKeepsAWorkersSessionForItsFolder(t *testing.T) {
	config, folder := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	c := startClaude(t, fakeClaude)
	begins := func(keep bool) string {
		t.Helper()
		channel, err := c.Open(t.Context(), SessionOptions{CWD: folder, Role: "worker", KeepSession: keep})
		if err != nil {
			t.Fatal(err)
		}
		defer channel.Close(t.Context())
		args, err := channel.(*claudeChannel).args([]byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, " ")
	}
	folder, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	id := claudeSessionID(folder)
	if args := begins(true); !strings.Contains(args, " --session-id "+id+" ") || strings.Contains(args, "--no-session-persistence") {
		t.Fatalf("the first worker begins with %s", args)
	}
	sessions := filepath.Join(config, "projects", "folder")
	others := filepath.Join(sessions, "11111111-2222-4333-8444-555555555555.jsonl")
	if err := errors.Join(os.MkdirAll(filepath.Join(sessions, id), 0o700), os.WriteFile(filepath.Join(sessions, id+".jsonl"), nil, 0o600), os.WriteFile(others, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if args := begins(true); !strings.Contains(args, " --resume "+id+" ") {
		t.Fatalf("the next worker begins with %s", args)
	}
	if args := begins(false); !strings.Contains(args, "--no-session-persistence") {
		t.Fatalf("another agent in the folder begins with %s", args)
	}
	if err := ForgetSession(folder); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(sessions); err != nil || len(left) != 1 || left[0].Name() != filepath.Base(others) {
		t.Fatalf("left behind: %v, %v", left, err)
	}
}
