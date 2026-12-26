package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// A part's worker and its check share the project's package caches, which go
// with the project's last copy.
func TestWorkerAndCheckShareTheProjectCacheUntilTheLastCopyGoes(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	ctx := t.Context()
	part := s.Plan.Parts[0]
	tree, err := e.cfg.Workspaces.Prepare(ctx, s.Repository, s.Members[0].Anchor)
	if err != nil {
		t.Fatal(err)
	}
	s.Attempts, s.Completed = map[string]workspace.Worktree{part.ID: tree}, map[string]partReceipt{}
	s.Allowance = 6
	if err := errors.Join(e.projectPlan(ctx, s), e.save(ctx, s)); err != nil {
		t.Fatal(err)
	}
	var cache string
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		if req.Cache == "" || req.Cache != cache {
			t.Errorf("the check doesn't get the worker's cache: %q, %q", req.Cache, cache)
		}
		return checks.Result{Command: req.Command, Passed: true}, nil
	}}
	e.cfg.Runner = scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, _ runner.TurnOptions) (*runner.Turn, error) {
			// Go's module cache is read-only like this.
			cache = opts.Cache
			modules := filepath.Join(cache, "go-mod")
			if err := errors.Join(os.MkdirAll(modules, 0o700), os.WriteFile(filepath.Join(modules, "module.zip"), []byte("module"), 0o400), os.Chmod(modules, 0o500)); err != nil {
				return nil, err
			}
			if err := callRunCheck(ctx); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "installed"})
		}), nil
	})
	if result := e.runPart(ctx, s, part, tree, false, filepath.Join(t.TempDir(), "packet.json")); result.err != nil {
		t.Fatal(result.err)
	}
	if err := e.reconcileCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache, "go-mod", "module.zip")); err != nil {
		t.Fatalf("the cache went while the project had copies: %v", err)
	}
	s.Attempts, s.Delivery = nil, nil
	if err := e.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{tree.Path, cache} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s outlived the project's last copy: %v", gone, err)
		}
	}
}

// Startup cleans what a killed run or a removed project left in the app's
// folder, after saving unsaved work on an archive ref, in a removed project's
// repository too, and a removed project's cache. The folders the project
// still uses, its cache, and the operator's own worktree and branch stay.
func TestStartupCleansLeftoversOfAnEarlierRun(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	ctx := t.Context()
	repo := s.Repository.Folder
	live := candidateOf(s).Worktree.Path
	leftover := func(p workspace.Project) (path, ref string) {
		t.Helper()
		tree, err := e.cfg.Workspaces.PrepareWork(ctx, []workspace.Checkout{{Project: p, Commit: p.InitialTip}})
		if err != nil {
			t.Fatal(err)
		}
		gittest.Write(t, tree.Path, "unsaved.txt", "unsaved work\n")
		return tree.Path, filepath.Base(filepath.Dir(tree.Path)) + ":unsaved.txt"
	}
	old, saved := leftover(s.Repository)
	removedRepo := filepath.Join(t.TempDir(), "removed")
	gittest.Repo(t, removedRepo, gittest.Files{"readme.txt": "start\n"})
	orphan, orphanSaved := leftover(attachRepo(t, e.cfg.Workspaces, removedRepo))
	crashed := filepath.Join(filepath.Dir(filepath.Dir(live)), "worktree-crashed")
	gittest.Write(t, crashed, "half.txt", "stopped while it was set up")
	cache, err := e.cfg.Workspaces.CacheFolder(s.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := e.cfg.Workspaces.CacheFolder("project-removed")
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, cache, "go-mod/module.zip", "module")
	gittest.Write(t, removed, "go-mod/module.zip", "module")
	if err := os.Chmod(filepath.Join(removed, "go-mod"), 0o500); err != nil {
		t.Fatal(err)
	}
	operator := filepath.Join(t.TempDir(), "operator-tree")
	gittest.Git(t, repo, "worktree", "add", "-b", "operator-topic", operator, s.Members[0].Anchor)

	if err := e.reconcileCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, repo, "show", "refs/agentchat/archives/"+s.ProjectID+"/"+saved); got != "unsaved work" {
		t.Fatalf("the archive ref lost the leftover's unsaved file: %q", got)
	}
	if got := gittest.Git(t, removedRepo, "show", "refs/agentchat/archives/removed-project/"+orphanSaved); got != "unsaved work" {
		t.Fatalf("the removed project's folder lost its unsaved file: %q", got)
	}
	for _, gone := range []string{old, orphan, crashed, removed} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("startup kept the leftover %s: %v", gone, err)
		}
	}
	for _, kept := range []string{live, cache, operator} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("startup removed %s: %v", kept, err)
		}
	}
	if list := gittest.Git(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "/"+filepath.Base(operator)) {
		t.Fatalf("Git's worktree list is wrong after the cleanup:\n%s", list)
	}
	gittest.Git(t, repo, "rev-parse", "--verify", "refs/heads/operator-topic")
}
