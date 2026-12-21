package runner

import (
	"testing"
	"time"
)

func TestProgressIncludesOnlyProviderClassifiedIntermediateProse(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var client Runner
			if provider == "codex" {
				codex, _ := startFixture(t, time.Second)
				client = codex
			} else {
				client = newClaudeFixture(t, time.Second)
			}
			channel, err := client.Open(t.Context(), SessionOptions{CWD: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer channel.Close(t.Context())
			events := collect(t, startTurn(t, channel, "prose", "progress"), OutcomeCompleted)
			count := 0
			for _, event := range events {
				if event.Kind != EventProgress {
					continue
				}
				count++
				if event.Text != "I found the cause." || len(event.Data) != 0 {
					t.Fatalf("unexpected commentary payload: %+v", event)
				}
			}
			if count != 1 {
				t.Fatalf("got %d progress events, want 1", count)
			}
		})
	}
}
