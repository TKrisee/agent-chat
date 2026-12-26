package runner

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/shell/shelltest"
)

const echoSchema = `{"type":"object","properties":{"echo":{"type":"string"}},"required":["echo"],"additionalProperties":false}`

func startTurn(t *testing.T, c Channel, input string) *Turn {
	t.Helper()
	turn, err := c.Start(t.Context(), TurnOptions{Input: input, Schema: []byte(echoSchema)})
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func collect(t *testing.T, turn *Turn, want string) []Event {
	t.Helper()
	var events []Event
	deadline := time.After(patience)
	for {
		select {
		case event, ok := <-turn.Events:
			if ok {
				events = append(events, event)
				continue
			}
			if len(events) < 1 || events[len(events)-1].Outcome != want {
				t.Fatalf("want %s, got %+v", want, events)
			}
			return events
		case <-deadline:
			t.Fatal("turn did not terminate")
		}
	}
}

func TestCodexChannelLifecycle(t *testing.T) {
	c := startCodex(t)
	directory := t.TempDir()
	options := SessionOptions{CWD: directory, WritableRoot: directory, Model: "synthetic", Effort: "low"}
	channel := openChannel(t, c, options)
	independent := openChannel(t, c, SessionOptions{CWD: directory})
	first := collect(t, startTurn(t, channel, "first"), OutcomeCompleted)
	if first[0].Kind != EventFinal || string(first[0].Data) != `{"echo":"first"}` {
		t.Fatalf("incorrect final: %+v", first[0])
	}
	running := startTurn(t, channel, "pending")
	scratch := channel.(*session).scratch
	if info, err := os.Stat(scratch.tmp()); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatalf("worker scratch should be private while running: %v", err)
	}

	if _, err := channel.Start(t.Context(), TurnOptions{Input: "pending", Schema: []byte(echoSchema)}); !errors.Is(err, ErrTurnActive) {
		t.Fatalf("wanted active-turn rejection, got %v", err)
	}
	other := startTurn(t, independent, "pending")
	if err := running.Steer(t.Context(), "corrected"); err != nil {
		t.Fatal(err)
	}
	if err := other.Interrupt(t.Context()); err != nil {
		t.Fatal(err)
	}
	corrected := collect(t, running, OutcomeCompleted)
	if string(corrected[0].Data) != `{"echo":"corrected"}` {
		t.Fatalf("incorrect steered result: %+v", corrected[0])
	}
	collect(t, other, OutcomeInterrupted)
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

	abandoned := startTurn(t, channel, "pending")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	collect(t, abandoned, OutcomeDisconnected)
	t.Cleanup(func() { _ = scratch.close() })
	reopened := openChannel(t, startCodex(t), options)
	rebuilt := collect(t, startTurn(t, reopened, "rebuild from saved job"), OutcomeCompleted)
	if err := reopened.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if string(rebuilt[0].Data) != `{"echo":"rebuild from saved job"}` {
		t.Fatalf("failed to rebuild in a fresh session: %+v", rebuilt)
	}
}

// Stopping Codex also stops the processes its app server started.
func TestCodexCloseStopsTheAppServersChildren(t *testing.T) {
	record := filepath.Join(t.TempDir(), "child")
	t.Setenv("SLOP_MACHINE_FIXTURE_CHILD", record)
	c := startCodex(t)
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if !shelltest.Running(pid) {
		t.Fatal("the app server has no child to stop")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(patience); shelltest.Running(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the app server's child outlived Close")
		}
	}
}

func TestCodexTurnFailures(t *testing.T) {
	c := startCodex(t)
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir()})
	collect(t, startTurn(t, channel, "limit"), OutcomeLimited)
	collect(t, startTurn(t, channel, "retry-limit"), OutcomeCompleted)
	collect(t, startTurn(t, channel, "malformed"), OutcomeFailed)
	stall := func(window time.Duration) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.stall = window
	}
	stall(shortStall)
	collect(t, startTurn(t, channel, "pending"), OutcomeStalled)
	stall(patience)
	collect(t, startTurn(t, channel, "working"), OutcomeCompleted)
}

func TestCodexUnsubscribeFailureKeepsOtherChannel(t *testing.T) {
	c := startCodex(t)
	dir := t.TempDir()
	rejected := openChannel(t, c, SessionOptions{CWD: dir, DeveloperInstructions: "reject unsubscribe"})
	other := openChannel(t, c, SessionOptions{CWD: dir})
	active := startTurn(t, other, "pending")
	if err := rejected.Close(t.Context()); err == nil {
		t.Fatal("expected unsubscribe failure")
	}
	if err := active.Steer(t.Context(), "survived"); err != nil {
		t.Fatal(err)
	}
	collect(t, active, OutcomeCompleted)
}

func TestCodexCommandActivity(t *testing.T) {
	c := startCodex(t)
	channel := openChannel(t, c, SessionOptions{CWD: t.TempDir(), Role: "narrow-ready"})
	events := collect(t, startTurn(t, channel, "metered"), OutcomeCompleted)
	var activity []Event
	for _, event := range events {
		if event.Kind == EventActivity {
			activity = append(activity, event)
		}
	}
	if len(activity) != 2 {
		t.Fatalf("command activity missing: %+v", events)
	}
	for i, got := range activity {
		if got.Activity == nil || got.Activity.Kind != "command" ||
			got.Activity.Active != (i == 0) || got.Text != "" || len(got.Data) != 0 {
			t.Fatalf("unsafe or missing command activity: %+v", got.Activity)
		}
	}
}

// A turn's TMPDIR and private home are emptied after it, read-only module
// cache folders included, and removed with the session.
func TestCodexTurnScratchIsEmptiedAfterEachTurn(t *testing.T) {
	c := startCodex(t)
	directory := t.TempDir()
	channel := openChannel(t, c, SessionOptions{CWD: directory, WritableRoot: directory})
	turn := startTurn(t, channel, "pending")
	scratch := channel.(*session).scratch
	locked := filepath.Join(scratch.privateHome(), "go", "pkg", "mod")
	if err := os.MkdirAll(locked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), []byte("x"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0500); err != nil {
		t.Fatal(err)
	}
	if err := turn.Steer(t.Context(), "done"); err != nil {
		t.Fatal(err)
	}
	collect(t, turn, OutcomeCompleted)
	if entries, err := os.ReadDir(scratch.temp.Path); err != nil || len(entries) != 0 {
		t.Fatalf("a turn's files outlived it: %v %v", entries, err)
	}
	collect(t, startTurn(t, channel, "next"), OutcomeCompleted)
	if err := channel.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratch.temp.Path); !os.IsNotExist(err) {
		t.Fatalf("session close left the turn's temporary folder: %v", err)
	}
}

func TestTurnSchemaFailureIsNotDispatched(t *testing.T) {
	channel := &session{c: &Codex{w: &wire{}}}
	if _, err := channel.Start(t.Context(), TurnOptions{Input: "input", Schema: []byte(`[`)}); !errors.Is(err, ErrTurnNotDispatched) {
		t.Fatalf("pre-dispatch result: %v", err)
	}
}
