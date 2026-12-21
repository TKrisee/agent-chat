package checks

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestInstalledCompositeCheckReadOnlySibling(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_LIVE") != "1" {
		t.Skip("requires explicit opt-in to installed local sandbox")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := e.Probe(ctx, ToolchainGo); err != nil {
		t.Fatal(err)
	}
	work, sibling := freezeFixture(t, e), freezeFixture(t, e)
	// t.TempDir may be rooted at /var/folders on macOS, while real
	// workspace.Manager composites supply physical /private/var paths.
	sibling, err = filepath.EvalSymlinks(sibling)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.repository(ctx, sibling); err != nil {
		t.Fatalf("fixture is not a linked worktree: %v", err)
	}
	marker := filepath.Join(sibling, "sentinel")
	writeFixture(t, marker, []byte("protected"))
	if err := os.Symlink(sibling, filepath.Join(work, "sibling")); err != nil {
		t.Fatal(err)
	}
	command := "test \"$(cat " + strconv.Quote(marker) + ")\" = protected && " +
		"test \"$(cat sibling/sentinel)\" = protected && touch allowed && " +
		"if touch sibling/forbidden 2>/dev/null; then exit 13; fi && " +
		"if touch " + strconv.Quote(filepath.Join(sibling, "forbidden")) + " 2>/dev/null; then exit 14; fi && " +
		"if cat sibling/.git >/dev/null 2>&1; then exit 15; fi"
	result, err := e.Run(ctx, Request{
		Worktree: work, TreeID: "composite-fixture", Toolchain: ToolchainGo, Timeout: 20 * time.Second,
		Command: command, Warm: true, CompositeReadRoots: []string{sibling},
	})
	if err != nil || !result.Passed {
		t.Fatalf("composite check read/write boundary failed: %v, %s", err, result.Stderr)
	}
	if _, err := os.Stat(filepath.Join(sibling, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("sibling was modified")
	}
}
