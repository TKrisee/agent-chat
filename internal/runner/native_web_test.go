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
}
