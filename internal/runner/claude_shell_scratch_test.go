package runner

import (
	"io"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/platform"
)

// What a command of Claude's leaves running ends with the command, which
// keeps its exit status.
func TestClaudeCommandLeavesNothingRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Claude has no shell of its own on Windows")
	}
	scratch, err := newTurnScratch("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.close() })
	if err := writeClaudeShellEnv(scratch); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", ". "+shellQuote(claudeShellEnv(scratch))+"; sleep 60 & exit 3")
	out, err := cmd.StdoutPipe() // open for as long as the server stand-in runs
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	group := platform.NewGroup(cmd)
	if err := group.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(out)
	_ = cmd.Wait()
	if time.Since(started) > 30*time.Second || cmd.ProcessState.ExitCode() != 3 {
		t.Fatalf("left running for %s, exit status %d", time.Since(started), cmd.ProcessState.ExitCode())
	}
}
