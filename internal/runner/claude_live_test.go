package runner

import (
	"os"
	"testing"
	"time"
)

// TestClaudeInstalledBoundarySmoke spends exactly two model turns on
// disposable synthetic files. It is never enabled in the ordinary suite.
func TestClaudeInstalledBoundarySmoke(t *testing.T) {
	executable := os.Getenv("AGENTCHAT_CLAUDE_LIVE")
	if executable == "" {
		t.Skip("requires explicit opt-in to installed Claude and synthetic model turns")
	}
	capabilities := os.Getenv("AGENTCHAT_CLAUDE_CAPABILITY_DIR")
	if capabilities == "" {
		t.Fatal("set AGENTCHAT_CLAUDE_CAPABILITY_DIR to the private app capability directory")
	}
	c, err := NewClaude(t.Context(), Config{Executable: executable, RequestTimeout: 15 * time.Second, StallTimeout: 45 * time.Second, ClaudeCapabilityDir: capabilities})
	if err != nil {
		t.Fatal("installed Claude capability check failed")
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.VerifyWrites(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !c.WritesVerified() {
		t.Fatal("Claude probe did not persist write capability")
	}
}
