package runner

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestBenchmarkUsageUsesOnlyMatchingTurn(t *testing.T) {
	turn := Turn{id: "active"}
	const params = `{"tokenUsage":{"last":{"inputTokens":112,"cachedInputTokens":30,"outputTokens":24},"total":{"inputTokens":999}}}`
	turn.observeBenchmarkUsage(frame{turn: "other", params: params})
	if turn.benchmarkUsage != nil {
		t.Fatal("foreign token count observed")
	}
	turn.observeBenchmarkUsage(frame{turn: "active", params: params})
	if got := turn.benchmarkUsage; got == nil || *got.InputTokens != 112 || *got.CachedInputTokens != 30 || *got.OutputTokens != 24 {
		t.Fatal("matching last-request token metrics missing")
	}
}

func TestBenchmarkCommandCountMatchesStartOnce(t *testing.T) {
	turn := Turn{}
	completion := frame{method: "item/completed", item: "command"}
	turn.observeCommand(completion)
	turn.observeCommand(frame{method: "item/started", item: "command"})
	turn.observeCommand(completion)
	turn.observeCommand(completion)
	if turn.completedCommands != 1 {
		t.Fatalf("completed commands = %d, want 1", turn.completedCommands)
	}
}

func TestBenchmarkCommandCountEmissionIsOptIn(t *testing.T) {
	for _, enabled := range []string{"0", "1"} {
		t.Run(enabled, func(t *testing.T) {
			t.Setenv("AGENTCHAT_BENCHMARK_TIMINGS", enabled)
			log, err := os.CreateTemp(t.TempDir(), "timing")
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			original := os.Stderr
			os.Stderr = log
			defer func() { os.Stderr = original }()
			c, _ := startFixture(t, time.Second)
			channel := openFixture(t, c, SessionOptions{CWD: t.TempDir(), Role: "intake"})
			collect(t, startTurn(t, channel, "metered", "metered"), OutcomeCompleted)
			data, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			count := strings.Count(string(data), "role=intake metric=commands-completed count=1")
			if (enabled == "1" && count != 1) || (enabled == "0" && strings.Contains(string(data), "agentchat-benchmark")) {
				t.Fatalf("unexpected opt-in timing output: %q", data)
			}
		})
	}
}
