package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const echoSchema = `{"type":"object","properties":{"echo":{"type":"string"}},"required":["echo"],"additionalProperties":false}`

func startFixture(t *testing.T, stall time.Duration) (*Codex, Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCHAT_FIXTURE_BINARY", executable)
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
 printf 'codex-cli %s\n' "${AGENTCHAT_FIXTURE_VERSION:-0.177.2}"
 exit 0
fi
if [ "${2:-}" = "generate-json-schema" ]; then
 for value do
  AGENTCHAT_FIXTURE_SCHEMA="$value"
 done
 export AGENTCHAT_FIXTURE_SCHEMA
fi
if [ "$2" != "generate-json-schema" ]; then
 case " $* " in
  *' --disable memories '*) ;;
  *) exit 83 ;;
 esac
fi
export AGENTCHAT_FIXTURE_PROCESS=1
exec "$AGENTCHAT_FIXTURE_BINARY" -test.run '^TestFixtureProcess$'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	config := Config{Executable: path, StallTimeout: stall, RequestTimeout: 2 * time.Second}
	c, err := NewCodex(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, config
}

func openFixture(t *testing.T, c *Codex, options SessionOptions) Channel {
	t.Helper()
	channel, err := c.Open(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	return channel
}

func startTurn(t *testing.T, c Channel, run, input string) *Turn {
	t.Helper()
	turn, err := c.Start(t.Context(), TurnOptions{RunID: run, Input: input, Schema: []byte(echoSchema)})
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func collect(t *testing.T, turn *Turn, want string) []Event {
	t.Helper()
	var events []Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-turn.Events:
			if ok {
				events = append(events, event)
				continue
			}
			if len(events) < 2 || events[0].Kind != EventSession || events[len(events)-1].Outcome != want {
				t.Fatalf("want %s, got %+v", want, events)
			}
			for _, e := range events {
				if e.RunID != events[0].RunID || e.TurnID != events[0].TurnID || e.Generation != events[0].Generation {
					t.Fatalf("incorrect event binding: %+v", e)
				}
			}
			return events
		case <-deadline:
			t.Fatal("turn did not terminate")
		}
	}
}

func TestCodexChannelLifecycle(t *testing.T) {
	c, config := startFixture(t, 5*time.Second)
	directory := t.TempDir()
	options := SessionOptions{CWD: directory, WritableRoot: directory, Model: "synthetic", Effort: "low"}
	channel := openFixture(t, c, options)
	independent := openFixture(t, c, SessionOptions{CWD: directory})
	first := collect(t, startTurn(t, channel, "run-1", "first"), OutcomeCompleted)
	if first[1].Kind != EventFinal || string(first[1].Data) != `{"echo":"first"}` {
		t.Fatalf("incorrect final: %+v", first[1])
	}
	running := startTurn(t, channel, "run-2", "pending")
	scratchPath := channel.(*session).scratch.path
	modePath := filepath.Join(channel.(*session).scratch.telemetryDirectory(), "mode")
	if mode, err := os.ReadFile(modePath); err != nil || !strings.HasPrefix(string(mode), "off ") {
		t.Fatalf("worker Go telemetry mode was not disabled: %q, %v", mode, err)
	}

	if info, err := os.Stat(filepath.Join(scratchPath, "tmp")); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("worker scratch should be private while running: %v", err)
	}

	if _, err := channel.Start(t.Context(), TurnOptions{RunID: "duplicate", Input: "pending", Schema: []byte(echoSchema)}); !errors.Is(err, ErrTurnActive) {
		t.Fatalf("wanted active-turn rejection, got %v", err)
	}
	other := startTurn(t, independent, "run-3", "pending")
	if err := running.Steer(t.Context(), "corrected"); err != nil {
		t.Fatal(err)
	}
	if err := other.Interrupt(t.Context()); err != nil {
		t.Fatal(err)
	}
	corrected := collect(t, running, OutcomeCompleted)
	if _, err := os.Stat(scratchPath); !os.IsNotExist(err) {
		t.Fatalf("confirmed terminal left worker scratch: %v", err)
	}
	if string(corrected[1].Data) != `{"echo":"corrected"}` {
		t.Fatalf("incorrect steered result: %+v", corrected[1])
	}
	interrupted := collect(t, other, OutcomeInterrupted)
	if first[0].ThreadID == interrupted[0].ThreadID {
		t.Fatal("distinct channels shared a thread")
	}
	if err := independent.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if pages, err := c.Models(t.Context()); err != nil || len(pages) != 2 {
		t.Fatalf("models: %q, %v", pages, err)
	}
	if _, err := c.RateLimits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}

	packet := filepath.Join(directory, "rebuild.txt")
	if err := os.WriteFile(packet, []byte("rebuild from saved job"), 0600); err != nil {
		t.Fatal(err)
	}
	abandoned := startTurn(t, channel, "abandoned", "pending")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	collect(t, abandoned, OutcomeDisconnected)
	fresh, err := NewCodex(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	saved, err := os.ReadFile(packet)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := collect(t, startTurn(t, openFixture(t, fresh, options), "run-4", string(saved)), OutcomeCompleted)
	if first[0].Generation == rebuilt[0].Generation || first[0].ThreadID == rebuilt[0].ThreadID ||
		!strings.Contains(string(rebuilt[1].Data), string(saved)) {
		t.Fatalf("failed to rebuild in a fresh session: %+v", rebuilt)
	}
}

func TestCodexTurnFailures(t *testing.T) {
	c, _ := startFixture(t, 250*time.Millisecond)
	channel := openFixture(t, c, SessionOptions{CWD: t.TempDir()})
	result := collect(t, startTurn(t, channel, "limited", "limit"), OutcomeLimited)
	if result[1].Kind != EventLimit {
		t.Fatalf("missing usage limit event: %+v", result)
	}
	retry := collect(t, startTurn(t, channel, "retry-limit", "retry-limit"), OutcomeCompleted)
	for _, event := range retry {
		if event.Kind == EventLimit {
			t.Fatal("retrying provider error was reported as a confirmed limit")
		}
	}
	collect(t, startTurn(t, channel, "invalid", "malformed"), OutcomeFailed)
	collect(t, startTurn(t, channel, "stalled", "pending"), OutcomeStalled)
	collect(t, startTurn(t, channel, "recovered", "working"), OutcomeCompleted)
}

func TestCodexSchemaProjection(t *testing.T) {
	c, _ := startFixture(t, time.Second)
	schema, err := c.w.schema(context.Background(), []byte(`{"$id":"local","$defs":{"answer":{"type":["string","null"],"enum":["accepted",null]}},"type":"object","additionalProperties":false,"required":["answer"],"properties":{"answer":{"$ref":"#/$defs/answer"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		value string
		valid bool
	}{
		{`{"answer":"accepted"}`, true}, {`{"answer":null}`, true}, {`{"answer":"other"}`, false},
		{`{"answer":42}`, false}, {`{}`, false}, {`{"answer":null,"extra":false}`, false},
		{`{"answer":null} {"answer":null}`, false},
	} {
		if err := c.w.validate(schema, test.value); (err == nil) != test.valid {
			t.Errorf("validate %s: %v", test.value, err)
		}
	}
}

func TestCodexUnsubscribeFailureKeepsOtherChannel(t *testing.T) {
	c, _ := startFixture(t, time.Second)
	dir := t.TempDir()
	rejected := openFixture(t, c, SessionOptions{CWD: dir, DeveloperInstructions: "reject unsubscribe"})
	other := openFixture(t, c, SessionOptions{CWD: dir})
	active := startTurn(t, other, "surviving", "pending")
	if err := rejected.Close(t.Context()); err == nil {
		t.Fatal("expected unsubscribe failure")
	}
	if err := active.Steer(t.Context(), "survived"); err != nil {
		t.Fatal(err)
	}
	collect(t, active, OutcomeCompleted)
}

func TestCodexBenchmarkCommandMetadata(t *testing.T) {
	t.Setenv("AGENTCHAT_BENCHMARK_TIMINGS", "1")
	c, _ := startFixture(t, time.Second)
	channel := openFixture(t, c, SessionOptions{CWD: t.TempDir(), Role: "narrow-ready"})
	events := collect(t, startTurn(t, channel, "metered", "metered"), OutcomeCompleted)
	if len(events) != 7 || events[2].Kind != EventCommand || events[4].ExitCode == nil || *events[4].ExitCode != 0 {
		t.Fatalf("metered command lifecycle missing: %+v", events)
	}
	for i, index := range []int{1, 3} {
		got := events[index]
		if got.Kind != EventActivity || got.Activity == nil || got.Activity.Kind != "command" ||
			got.Activity.Label != "Running a command" || got.Activity.Active != (i == 0) || got.Text != "" || len(got.Data) != 0 {
			t.Fatalf("unsafe or missing command activity: %+v", got.Activity)
		}
	}
}
