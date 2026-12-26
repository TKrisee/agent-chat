package runner

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeCodex and fakeClaude are the stand-in CLIs: this test binary under
// their names. They check how the app started them.
var fakeCodex, fakeClaude string

func TestMain(m *testing.M) {
	switch program := strings.TrimSuffix(filepath.Base(os.Args[0]), exe); program {
	case "codex":
		codexCLI()
	case "claude":
		claudeCLI()
	case "child":
		time.Sleep(5 * time.Minute)
		os.Exit(0)
	}
	os.Exit(run(m))
}

var exe = map[string]string{"windows": ".exe"}[runtime.GOOS]

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "slop-machine-fake-cli-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	executable, err := os.Executable()
	fakeCodex, fakeClaude = filepath.Join(dir, "codex"+exe), filepath.Join(dir, "claude"+exe)
	if err := errors.Join(err, os.Link(executable, fakeCodex), os.Link(executable, fakeClaude)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func answerVersion(version string) {
	if slices.Equal(os.Args[1:], []string{"--version"}) {
		fmt.Println(version)
		os.Exit(0)
	}
}

func codexCLI() {
	answerVersion("codex-cli " + cmp.Or(os.Getenv("SLOP_MACHINE_FIXTURE_VERSION"), "0.177.2"))
	if !strings.Contains(strings.Join(os.Args, " "), " --disable memories -c notify=[] ") {
		os.Exit(83)
	}
	if record := os.Getenv("SLOP_MACHINE_FIXTURE_CHILD"); record != "" {
		child := exec.Cmd{Path: os.Args[0], Args: []string{"child"}}
		if child.Start() != nil || os.WriteFile(record, []byte(strconv.Itoa(child.Process.Pid)), 0600) != nil {
			os.Exit(84)
		}
	}
	codexProcess()
}

func claudeCLI() {
	answerVersion("2.1.353 (Claude Code)")
	session := slices.Index(os.Args, "--restricted")
	if session < 1 || os.Args[session+1] != "--strict-mcp-config" ||
		os.Args[session-1] != "--no-session-persistence" && os.Args[session-2] != "--session-id" && os.Args[session-2] != "--resume" {
		os.Exit(82)
	}
	if os.Getenv("CLAUDE_CODE_DISABLE_AUTO_MEMORY") != "1" {
		os.Exit(83)
	}
	if file := slices.Index(os.Args, "--append-system-prompt-file"); file > 0 {
		if instructions, err := os.ReadFile(os.Args[file+1]); err != nil || len(instructions) == 0 {
			os.Exit(84)
		}
	}
	claudeProcess(os.Args[slices.Index(os.Args, "--tools")+1] == "")
}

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
