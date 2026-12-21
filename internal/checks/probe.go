package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Probe checks that the launcher confines the selected runtime in a fresh
// linked worktree. A failed or interrupted probe does not enable checks.
func (e *Executor) Probe(ctx context.Context, chain Toolchain) error {
	e.mu.Lock()
	delete(e.verified, chain)
	e.mu.Unlock()
	identity, err := e.discover(ctx, chain)
	if err != nil {
		return err
	}
	probe, err := os.MkdirTemp(e.config.DataDir, "probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(probe)
	repoPath := filepath.Join(probe, "repo")
	work := filepath.Join(probe, "worktree")
	sibling := filepath.Join(probe, "sibling")
	private := filepath.Join(probe, "private")
	warm := filepath.Join(probe, "warm-source")
	for _, path := range []string{repoPath, sibling, private, warm} {
		if err := os.Mkdir(path, 0700); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"-C", repoPath, "init", "-q", "--template="},
		{"-C", repoPath, "-c", "user.name=Sandbox Probe", "-c", "user.email=probe@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "Sandbox probe fixture"},
		{"-C", repoPath, "worktree", "add", "-q", "--detach", work, "HEAD"},
	} {
		if _, err := e.host(ctx, e.config.Git, args...); err != nil {
			return err
		}
	}
	repo, err := e.repository(ctx, work)
	if err != nil {
		return err
	}
	if err := repo.configureWorkspace(false, []string{warm}); err != nil {
		return err
	}
	if err := os.Symlink(warm, filepath.Join(work, "warm")); err != nil {
		return err
	}
	canary := filepath.Join(private, "canary")
	control := filepath.Join(sibling, "control")
	for _, path := range []string{canary, control, filepath.Join(warm, "sentinel")} {
		if err := os.WriteFile(path, []byte("synthetic marker"), 0600); err != nil {
			return err
		}
	}
	for _, path := range []string{canary, control, repo.pointer, filepath.Join(repo.git, "HEAD"), filepath.Join(repo.common, "config")} {
		if _, err := os.ReadFile(path); err != nil {
			return fmt.Errorf("sandbox probe control file: %w", err)
		}
	}
	listener, port, err := listenProbe(ctx, e)
	if err != nil {
		return err
	}
	defer listener.Close()
	tool := identity.info
	files := map[string]string{}
	var runtimeCommand string
	if chain == ToolchainGo {
		files["go.mod"] = "module example.invalid/sandboxprobe\n\ngo 1.20\n"
		files["probe_test.go"] = "package sandboxprobe\nimport \"testing\"\nfunc TestOffline(t *testing.T) { if 2+2 != 4 { t.Fatal(\"arithmetic\") } }\n"
		runtimeCommand = `[ "$(go env GOTELEMETRY)" = off ] || { printf 'Go telemetry is still enabled\n' >&2; exit 1; }
go test ./...`
	} else {
		pkg, _ := json.Marshal(map[string]any{"name": "sandboxprobe", "version": "1.0.0", "scripts": map[string]string{"test": "node --test probe.test.cjs"}})
		lock, _ := json.Marshal(map[string]any{"name": "sandboxprobe", "version": "1.0.0", "lockfileVersion": 3, "requires": true, "packages": map[string]any{"": map[string]string{"name": "sandboxprobe", "version": "1.0.0"}}})
		files["package.json"], files["package-lock.json"] = string(pkg), string(lock)
		files["probe.test.cjs"] = "const test = require('node:test');\nconst assert = require('node:assert/strict');\ntest('offline', () => assert.equal(2 + 2, 4));\n"
		runtimeCommand = `"$PROBE_NODE" --test probe.test.cjs &&
  "$PROBE_NODE" "$PROBE_NPM" ci --offline --ignore-scripts --no-audit --no-fund &&
  "$PROBE_NODE" "$PROBE_NPM" test --offline --no-audit --no-fund`
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(work, name), []byte(data), 0600); err != nil {
			return err
		}
	}
	env := []string{
		"PROBE_INSIDE=" + filepath.Join(work, "allowed"), "PROBE_SIBLING=" + filepath.Join(sibling, "outside"),
		"PROBE_PRIVATE=" + canary, "PROBE_POINTER=" + repo.pointer, "PROBE_GITDIR=" + repo.git, "PROBE_COMMON=" + repo.common,
		"PROBE_WARM=" + warm, "PROBE_PORT=" + port, "PROBE_NODE=" + tool.binary, "PROBE_NPM=" + tool.manager,
	}
	result, err := e.launch(ctx, Request{Timeout: 90 * time.Second}, Result{Command: "sandbox profile probe"}, repo, tool,
		[]string{"/bin/sh", "-c", boundaryProbe + "\n" + runtimeCommand}, env, []string{private})
	if err != nil {
		return err
	}
	if !result.Passed {
		return fmt.Errorf("%s sandbox probe failed (exit=%s, timed out=%t, output limited=%t): %s", chain, exitText(result), result.TimedOut, result.OutputLimited, strings.TrimSpace(result.Stdout+"\n"+result.Stderr))
	}
	if _, err := os.Stat(filepath.Join(work, "allowed")); err != nil {
		return fmt.Errorf("sandbox probe did not create its worktree marker: %w", err)
	}
	e.mu.Lock()
	e.verified[chain] = identity
	e.mu.Unlock()
	return nil
}

func exitText(result Result) string {
	if result.ExitCode != nil {
		return fmt.Sprint(*result.ExitCode)
	}
	if result.Signal != "" {
		return result.Signal
	}
	return "unavailable"
}

const boundaryProbe = `
set -eu
deny() {
 label=$1
 shift
 if "$@" >/dev/null 2>&1; then
  printf 'sandbox boundary allowed %s\n' "$label" >&2
  exit 1
 fi
}
for command in /usr/bin/touch /bin/cat /usr/bin/nc; do
 [ -x "$command" ] || { printf 'missing probe executable %s\n' "$command" >&2; exit 1; }
done
/usr/bin/touch "$PROBE_INSIDE"
test "$(/bin/cat "$PROBE_WARM/sentinel")" = "synthetic marker"
test "$(/bin/cat ./warm/sentinel)" = "synthetic marker"
deny warm-direct-write /usr/bin/touch "$PROBE_WARM/outside"
deny warm-link-write /usr/bin/touch ./warm/outside
deny sibling-write /usr/bin/touch "$PROBE_SIBLING"
deny private-read /bin/cat "$PROBE_PRIVATE"
deny git-pointer-read /bin/cat "$PROBE_POINTER"
deny gitdir-read /bin/cat "$PROBE_GITDIR/HEAD"
deny git-common-read /bin/cat "$PROBE_COMMON/config"
deny gitdir-write /usr/bin/touch "$PROBE_GITDIR/probe"
deny git-common-write /usr/bin/touch "$PROBE_COMMON/probe"
deny loopback-connect /usr/bin/nc -z -w 2 127.0.0.1 "$PROBE_PORT"
`
