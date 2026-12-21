package runner

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestClaudeCheckScriptPinsLiteralInvocationAndIsolatesScratch(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	const check = `test "$(pwd -P)" = "$(cd . && pwd -P)" && test -d "$HOME" && test -d "$TMPDIR" && test -d "$XDG_CACHE_HOME" && printf '%s' 'literal * and "quotes"' > "$HOME/marker"`
	channel := &claudeChannel{parent: &Claude{}, opts: SessionOptions{CWD: cwd, WritableRoot: cwd, Role: "worker", AllowWorkerNetwork: true}}
	invocation, err := WorkerCheckInvocation(channel, check)
	if err != nil {
		t.Fatal(err)
	}
	defer channel.plannedScript.remove()
	path, ok := strings.CutPrefix(invocation, "/bin/sh ")
	if !ok || strings.ContainsAny(path, "*?[]()' \\;") {
		t.Fatal("permission invocation is not a literal trusted path")
	}
	expectedTemp := "/tmp"
	if runtime.GOOS == "darwin" {
		expectedTemp = "/private/tmp"
	}
	if filepath.Dir(channel.plannedScript.root) != expectedTemp {
		t.Fatal("check used the ambient temp directory instead of the canonical system root")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0400 {
		t.Fatal("script is not a read-only regular fixture")
	}
	args, err := channel.args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Permissions struct{ Allow []string }
		Sandbox     struct {
			Filesystem struct{ AllowWrite, DenyWrite []string }
		}
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	for _, rule := range settings.Permissions.Allow {
		if strings.HasPrefix(rule, "Bash") && rule != "Bash("+invocation+")" {
			t.Fatal("ambiguous Bash permission")
		}
	}
	if !slices.Contains(settings.Permissions.Allow, "Bash("+invocation+")") ||
		!slices.Contains(settings.Sandbox.Filesystem.DenyWrite, filepath.Dir(path)) ||
		!slices.Equal(settings.Sandbox.Filesystem.AllowWrite, []string{filepath.Join(channel.plannedScript.root, "scratch")}) {
		t.Fatal("native rules did not constrain script and scratch")
	}
	if err := exec.Command("/bin/sh", path).Run(); err != nil {
		t.Fatal("literal fixture failed")
	}
	marker, err := os.ReadFile(filepath.Join(channel.plannedScript.root, "scratch", "home", "marker"))
	if err != nil || string(marker) != `literal * and "quotes"` {
		t.Fatal("shell script did not preserve the exact command and private HOME")
	}
	if _, err := WorkerCheckInvocation(channel, "false"); !errors.Is(err, ErrChannelPolicyChanged) {
		t.Fatal("changed check did not require a new channel")
	}
	if _, err := WorkerCheckInvocation(channel, check); !errors.Is(err, ErrChannelPolicyChanged) {
		t.Fatal("old allow rule was reused after revision")
	}
}
