package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerWorkspaceHomeAndProtectedLinks(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, warm := filepath.Join(home, "work"), filepath.Join(home, "source")
	for _, dir := range []string{work, warm} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	opts := SessionOptions{CWD: work, WritableRoot: work, Role: "worker", AllowWorkerNetwork: true, UseHomeFolder: true, WarmReadRoots: []string{warm}}
	actual, err := validateWorkerWorkspace(&opts)
	if err != nil || actual != home {
		t.Fatal("expected the canonical opt-in home")
	}
	codex := (workerScratch{path: filepath.Join(work, "scratch")}).policy(actual)["set"].(map[string]string)
	if codex["HOME"] != home || !pathContains(work, codex["TMPDIR"]) || !pathContains(work, codex["GOCACHE"]) {
		t.Fatal("Codex did not preserve private temp and cache with opt-in HOME")
	}
	scratch, err := newClaudeShellScratch(actual)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.remove() })
	env, err := os.ReadFile(scratch.envFile)
	if err != nil || !strings.Contains(string(env), "export HOME="+quoteCheckArgument(home)+"\n") ||
		!strings.Contains(string(env), "export TMPDIR="+quoteCheckArgument(filepath.Join(scratch.writable, "tmp"))+"\n") {
		t.Fatal("Claude Bash did not preserve private temp with opt-in HOME")
	}
	channel := &claudeChannel{parent: &Claude{}, opts: opts, shellScratch: scratch}
	args, err := channel.args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	settings := strings.Join(args, "\n")
	if !strings.Contains(settings, "Edit(/"+warm+"/**)") || !strings.Contains(settings, warm) {
		t.Fatal("Claude native settings omit a link write restriction")
	}
	for _, unsafe := range []SessionOptions{
		{CWD: work, Role: "lead", UseHomeFolder: true},
		{CWD: work, WritableRoot: work, Role: "worker", WarmReadRoots: []string{home}},
		{CWD: home, WritableRoot: home, Role: "worker", UseHomeFolder: true},
	} {
		if _, err := validateWorkerWorkspace(&unsafe); err == nil {
			t.Fatal("unsafe home or link scope accepted")
		}
	}
}
