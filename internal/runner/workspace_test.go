package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/platform"
)

func TestWorkerWorkspaceHome(t *testing.T) {
	home := canonicalTempDir(t)
	work := filepath.Join(home, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	opts := SessionOptions{CWD: work, WritableRoot: work, Role: "worker", AllowWorkerNetwork: true, UseHomeFolder: true}
	actual, err := validateWorkerWorkspace(&opts)
	if err != nil || actual != home {
		t.Fatal("expected the canonical opt-in home")
	}
	cache := filepath.Join(home, "cache")
	scratch, err := newTurnScratch("", actual, cache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.close() })
	codex := scratch.env()
	if codex["HOME"] != home || runtime.GOOS != "windows" && len(codex["TMPDIR"]) >= 40 || platform.Inside(home, codex["TMPDIR"]) || codex["TMPDIR"] != codex["TEMP"] || filepath.Dir(codex["TMPPREFIX"]) != codex["TMPDIR"] || codex["TMPDIR"] != codex["TMP"] {
		t.Fatal("Codex did not keep its private temp with opt-in HOME")
	}
	if err := errors.Join(scratch.prepare(), writeClaudeShellEnv(scratch)); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(claudeShellEnv(scratch))
	if err != nil || !strings.Contains(string(env), "export HOME="+shellQuote(home)+"\n") ||
		!strings.Contains(string(env), "export TMPDIR="+shellQuote(scratch.tmp())+"\n") ||
		!strings.Contains(string(env), "export XDG_CACHE_HOME="+shellQuote(cache)+"\n") {
		t.Fatal("Claude Bash did not preserve private temp with opt-in HOME")
	}
	channel := &claudeChannel{parent: &Claude{}, opts: opts, shellScratch: scratch}
	args, err := channel.args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Sandbox struct{ Filesystem struct{ AllowWrite []string } }
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if writes := settings.Sandbox.Filesystem.AllowWrite; !slices.Contains(writes, scratch.tmp()) || !slices.Contains(writes, cache) {
		t.Fatal("Claude Bash did not grant its exact short temp root and the project's cache")
	}
	for _, unsafe := range []SessionOptions{
		{CWD: work, Role: "lead", UseHomeFolder: true},
		{CWD: home, WritableRoot: home, Role: "worker", UseHomeFolder: true},
	} {
		if _, err := validateWorkerWorkspace(&unsafe); err == nil {
			t.Fatal("unsafe home scope accepted")
		}
	}
}
