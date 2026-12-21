package runner

import (
	"testing"
	"time"
)

func TestToolFreeChannelsUseProviderRestrictions(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var client Runner
			if provider == "codex" {
				c, _ := startFixture(t, time.Second)
				client = c
			} else {
				client = newClaudeFixture(t, time.Second)
			}
			dir := t.TempDir()
			if _, err := client.Open(t.Context(), SessionOptions{CWD: dir, WritableRoot: dir, NoTools: true}); err == nil {
				t.Fatal("tool-free route accepted a writable scope")
			}
			channel, err := client.Open(t.Context(), SessionOptions{CWD: dir, NoTools: true, DeveloperInstructions: "tool-free fixture"})
			if err != nil {
				t.Fatal(err)
			}
			defer channel.Close(t.Context())
			collect(t, startTurn(t, channel, "routing", "ordinary result"), OutcomeCompleted)
			if provider == "claude" {
				collect(t, startTurn(t, channel, "bad-tool", "activity"), OutcomeQuarantined)
			}
		})
	}
}
