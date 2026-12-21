//go:build darwin

package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func outsideFixture(t *testing.T) (*Executor, Request, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	repo, err := manager.Create(t.Context(), filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := manager.Prepare(t.Context(), repo, repo.InitialTip)
	if err != nil {
		t.Fatal(err)
	}
	executor := &Executor{config: Config{Git: "/usr/bin/git", DataDir: root, Codex: "/usr/bin/false"}, active: make(map[string]bool)}
	request := Request{Worktree: tree.Path, TreeID: tree.Base, Timeout: 3 * time.Second, ChecksOutsideSandbox: true, Warm: true,
		OutsideAuthorization: func(context.Context) error { return nil },
		OutsideVerify: func(ctx context.Context) error {
			head, err := manager.WorktreeHead(ctx, tree)
			if err != nil {
				return err
			}
			if head != tree.Base {
				return workspace.ErrStale
			}
			return nil
		},
	}
	return executor, request, root
}

func TestOutsideCheckRequiresApprovalAndDoesNotInheritSecrets(t *testing.T) {
	executor, request, root := outsideFixture(t)
	home, tmp := filepath.Join(root, "test-home"), filepath.Join(root, "test-tmp")
	for _, dir := range []string{home, tmp} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AGENTCHAT_PRIVATE_TEST_SECRET", "synthetic-secret")
	marker := filepath.Join(root, "outside-marker")
	request.Command = "test \"$HOME\" = " + strconv.Quote(home) + " && test \"$TMPDIR\" = " + strconv.Quote(tmp) +
		" && test -z \"${AGENTCHAT_PRIVATE_TEST_SECRET-}\" && printf outside > " + strconv.Quote(marker)
	denied := request
	denied.OutsideAuthorization = func(context.Context) error { return errors.New("approval was revoked") }
	if result, err := executor.Run(t.Context(), denied); err == nil || result.OutsideSandbox {
		t.Fatalf("revoked approval started a check: %+v %v", result, err)
	}
	stale := request
	stale.OutsideVerify = func(context.Context) error { return workspace.ErrStale }
	if result, err := executor.Run(t.Context(), stale); !errors.Is(err, workspace.ErrStale) || result.OutsideSandbox {
		t.Fatalf("stale snapshot started a check: %+v %v", result, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected check performed the planned write")
	}
	result, err := executor.Run(t.Context(), request)
	if err != nil || !result.Passed || !result.OutsideSandbox || result.TreeID != request.TreeID || result.Command != request.Command {
		t.Fatalf("valid exact outside check failed: %+v %v", result, err)
	}
	if bytes, err := os.ReadFile(marker); err != nil || string(bytes) != "outside" {
		t.Fatalf("planned outside write was not performed: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(request.Worktree, "outside-link")); err != nil {
		t.Fatal(err)
	}
	if result, err := executor.Run(t.Context(), request); err == nil || result.OutsideSandbox {
		t.Fatalf("external link reached host check: %+v %v", result, err)
	}
}

func TestOutsideCheckCannotEarnProofAfterChangingGitMetadata(t *testing.T) {
	executor, request, root := outsideFixture(t)
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", root)
	request.Command = "/usr/bin/git config --local agentchat-test.marker changed"
	result, err := executor.Run(t.Context(), request)
	if err == nil || !result.OutsideSandbox || result.Passed {
		t.Fatalf("metadata change earned a successful check: %+v, %v", result, err)
	}
}

func TestOutsideCheckCancelsOwnProcessGroup(t *testing.T) {
	executor, request, root := outsideFixture(t)
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", root)
	request.Timeout = 6 * time.Second
	marker := filepath.Join(root, "started")
	request.Command = "/bin/sleep 60 & printf ready > " + strconv.Quote(marker) + "; wait"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type completion struct {
		result Result
		err    error
	}
	finished := make(chan completion, 1)
	go func() { result, err := executor.Run(ctx, request); finished <- completion{result, err} }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case outcome := <-finished:
			t.Fatalf("check never became active: %+v", outcome)
		case <-deadline:
			t.Fatal("check did not become active")
		case <-tick.C:
			if _, err := os.Stat(marker); err == nil {
				cancel()
				select {
				case outcome := <-finished:
					if outcome.err != nil || !outcome.result.OutsideSandbox || !outcome.result.Cancelled || outcome.result.Passed {
						t.Fatalf("cancelled host check was not reaped: %+v", outcome)
					}
				case <-deadline:
					t.Fatal("cancelled check did not stop")
				}
				return
			}
		}
	}
}

func TestInstalledOutsideCheckHydratesDeclaredNodeDependency(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_LIVE") != "1" {
		t.Skip("requires explicit opt-in to installed sandbox and local loopback probe")
	}
	executor, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Probe(t.Context(), ToolchainNode); err != nil {
		t.Fatal(err)
	}
	tree := freezeFixture(t, executor)
	npmDependencyFixture(t, executor, tree)
	writeFixture(t, filepath.Join(tree, ".gitignore"), []byte("node_modules/\n"))
	for _, args := range [][]string{{"-C", tree, "add", "--", ".gitignore", "package.json", "package-lock.json"}, {"-C", tree, "-c", "user.name=Sandbox Probe", "-c", "user.email=probe@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Pinned node dependency"}} {
		if _, err := executor.host(t.Context(), executor.config.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := executor.host(t.Context(), executor.config.Git, "-C", tree, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	private := t.TempDir()
	t.Setenv("HOME", private)
	t.Setenv("TMPDIR", private)
	request := Request{Worktree: tree, TreeID: head, Timeout: 45 * time.Second, Warm: true, ChecksOutsideSandbox: true,
		Command:              `node -e 'if (require("agentchat-offline") !== 42) process.exit(1)'`,
		OutsideAuthorization: func(context.Context) error { return nil },
		OutsideVerify: func(ctx context.Context) error {
			actual, err := executor.host(ctx, executor.config.Git, "-C", tree, "rev-parse", "HEAD")
			if err != nil {
				return err
			}
			if head != actual {
				return workspace.ErrStale
			}
			return nil
		},
	}
	result, err := executor.Run(t.Context(), request)
	if err != nil || !result.OutsideSandbox || result.Passed {
		t.Fatalf("unhydrated check did not genuinely fail: %+v %v", result, err)
	}
	request.OutsidePrepare = "npm-ci"
	result, err = executor.Run(t.Context(), request)
	if err != nil || !result.Passed || !result.OutsideSandbox || result.Command != request.Command {
		t.Fatalf("hydrated exact check failed: %+v %v", result, err)
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "node_modules" || strings.HasPrefix(entry.Name(), ".agentchat-") {
			t.Fatalf("check left dependency output %q", entry.Name())
		}
	}
}
