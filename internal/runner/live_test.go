package runner

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestCodexInstalledSmoke opens one read-only session and requests one
// tool-free structured answer. Run it explicitly when live use is authorized.
func TestCodexInstalledSmoke(t *testing.T) {
	executable := os.Getenv("AGENTCHAT_CODEX_LIVE")
	if executable == "" {
		t.Skip("set AGENTCHAT_CODEX_LIVE to the authorized Codex executable")
	}
	c, err := NewCodex(t.Context(), Config{Executable: executable, RequestTimeout: 30 * time.Second, StallTimeout: 45 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	s, err := c.Open(t.Context(), SessionOptions{
		CWD:                   t.TempDir(),
		DeveloperInstructions: "This is a synthetic compatibility check. Use no tools, execute no commands, read no files, and return the requested structured answer only.",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.Start(t.Context(), TurnOptions{RunID: "installed-smoke", Input: `Return exactly {"echo":"app-server-smoke"}.`, Schema: []byte(echoSchema)})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(75 * time.Second)
	seenFinal := false
	seenEnd := false
	for !seenEnd {
		select {
		case e, ok := <-turn.Events:
			if !ok {
				t.Fatal("stream ended without outcome")
			}
			switch e.Kind {
			case EventCommand, EventFile:
				t.Fatal("unexpected tool activity in the synthetic smoke")
			case EventFinal:
				seenFinal = strings.Contains(string(e.Data), "app-server-smoke")
			case EventEnd:
				if e.Outcome != OutcomeCompleted {
					t.Fatalf("synthetic run ended with %s", e.Outcome)
				}
				seenEnd = true
			}
		case <-deadline:
			t.Fatal("installed Codex smoke timed out")
		}
	}
	if !seenFinal {
		t.Fatal("synthetic final answer was missing or incorrect")
	}
	if err := s.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}
