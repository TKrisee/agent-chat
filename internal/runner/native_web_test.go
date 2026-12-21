package runner

import (
	"strings"
	"testing"
)

func TestClaudeNativeWebKeepsRestrictedShellPolicy(t *testing.T) {
	s := &claudeChannel{parent: &Claude{}, opts: SessionOptions{Role: "worker", AllowWeb: true}}
	args, err := s.args([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range args {
		if arg == "--tools" &&
			(!strings.Contains(args[i+1], "WebSearch,WebFetch") || strings.Contains(args[i+1], "Bash")) {
			t.Fatalf("incorrect native tool boundary: %s", args[i+1])
		}
	}
	if !s.allowedTool("WebSearch") || !s.allowedTool("WebFetch") || s.allowedTool("Bash") {
		t.Fatal("incorrect native provider tool boundary")
	}
	s.opts.NoTools = true
	if s.allowedTool("WebSearch") || s.allowedTool("WebFetch") {
		t.Fatal("tool-free routing received native web")
	}
}

func TestCodexWebActivityUsesOnlyFixedLabels(t *testing.T) {
	activity := codexActivity("/fixture", frame{kind: "webSearch", params: `{"item":{"action":{"type":"openPage","url":"https://example.invalid/private"}}}`})
	if activity == nil || activity.Kind != "web-read" || activity.Label != "Reading a web page" || activity.Path != "" {
		t.Fatalf("native web leaked action data or had wrong category: %+v", activity)
	}
}

func TestWorkerNetworkRequiresExplicitWritableWorker(t *testing.T) {
	worker := SessionOptions{Role: "worker", WritableRoot: t.TempDir(), AllowWorkerNetwork: true}
	if !worker.workerNetworkEnabled() {
		t.Fatal("explicit writable worker denied network")
	}
	for _, opts := range []SessionOptions{
		{Role: "worker", WritableRoot: worker.WritableRoot},
		{Role: "worker", AllowWorkerNetwork: true},
		{Role: "lead", WritableRoot: worker.WritableRoot, AllowWorkerNetwork: true},
		{Role: "worker", WritableRoot: worker.WritableRoot, AllowWorkerNetwork: true, NoTools: true},
	} {
		if opts.workerNetworkEnabled() {
			t.Fatal("noneligible turn gained worker network")
		}
	}
}
