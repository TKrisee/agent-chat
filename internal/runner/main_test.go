package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeCodex and fakeClaude are the stand-in CLIs: scripts that check how the
// app started them and run this test binary as the CLI's process. They are
// written once, because macOS checks every new program at its first start.
var fakeCodex, fakeClaude string

const fakeCLIEnv = "SLOP_MACHINE_FAKE_CLI"

func TestMain(m *testing.M) {
	switch os.Getenv(fakeCLIEnv) {
	case "codex":
		codexProcess()
	case "claude":
		claudeProcess()
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "slop-machine-fake-cli-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	executable, err := os.Executable()
	fakeCodex, fakeClaude = filepath.Join(dir, "codex"), filepath.Join(dir, "claude")
	if err := errors.Join(err, os.WriteFile(fakeCodex, []byte(codexScript+"exec "+shellQuote(executable)+"\n"), 0700),
		os.WriteFile(fakeClaude, []byte(claudeScript+"exec "+shellQuote(executable)+"\n"), 0700)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

const codexScript = `#!/bin/sh
if [ "$1" = "--version" ]; then
 printf 'codex-cli %s\n' "${SLOP_MACHINE_FIXTURE_VERSION:-0.177.2}"
 exit 0
fi
case " $* " in
 *' --disable memories -c notify=[] '*) ;;
 *) exit 83 ;;
esac
if [ -n "$SLOP_MACHINE_FIXTURE_CHILD" ]; then
 sleep 300 </dev/null >/dev/null 2>&1 &
 echo $! > "$SLOP_MACHINE_FIXTURE_CHILD"
fi
export ` + fakeCLIEnv + `=codex
`

const claudeScript = `#!/bin/sh
if [ "$1" = "--version" ]; then
 printf '2.1.353 (Claude Code)\n'
 exit 0
fi
case " $* " in
 *' --no-session-persistence --restricted --strict-mcp-config '* ) ;;
 *' --session-id '*' --restricted --strict-mcp-config '* | *' --resume '*' --restricted --strict-mcp-config '* ) ;;
 *) exit 82 ;;
esac
case " $* " in
 *' --tools  --json-schema '* ) export SLOP_MACHINE_CLAUDE_FIXTURE_NO_TOOLS=1 ;;
esac
[ "$CLAUDE_CODE_DISABLE_AUTO_MEMORY" = 1 ] || exit 83
export ` + fakeCLIEnv + `=claude
`

// The fake CLIs answer at once. These limits only end a test that hangs, so
// a busy computer doesn't fail one; a test of the stall itself sets
// shortStall for the turn that must stall.
const (
	patience   = time.Minute
	shortStall = 100 * time.Millisecond
)

func startCodex(t *testing.T) *Codex {
	t.Helper()
	c, err := NewCodex(t.Context(), Config{Executable: fakeCodex, StallTimeout: patience, RequestTimeout: patience})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func startClaude(t *testing.T, executable string) *Claude {
	t.Helper()
	c, err := NewClaude(t.Context(), Config{Executable: executable, StallTimeout: patience, RequestTimeout: patience})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// eachCLI runs test on a fake CLI of each provider.
func eachCLI(t *testing.T, test func(*testing.T, Runner)) {
	t.Run("codex", func(t *testing.T) { test(t, startCodex(t)) })
	t.Run("claude", func(t *testing.T) { test(t, startClaude(t, fakeClaude)) })
}

func openChannel(t *testing.T, c Runner, options SessionOptions) Channel {
	t.Helper()
	channel, err := c.Open(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	return channel
}
