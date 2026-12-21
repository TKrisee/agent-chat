package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWarmInputCopyIsPrivateAndExcluded(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	seed := prepare(t, m, project, project.InitialTip)
	writeFile(t, seed.Path, ".gitignore", "cache/\n")
	commit := capture(t, m, seed, ".gitignore")
	runGit(t, m, project.Folder, "merge", "--ff-only", commit)
	source := filepath.Join(project.Folder, "cache")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, source, "payload", "operator data")
	if err := os.Symlink("payload", filepath.Join(source, "entry")); err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, commit)
	folders := []WarmFolder{{Path: "cache", Mode: "copy"}}
	if _, err := m.PrepareWarmInputs(ctx, tree, folders); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(tree.Path, "cache")
	got, err := os.ReadFile(filepath.Join(private, "entry"))
	if err != nil || string(got) != "operator data" {
		t.Fatalf("copy cannot read relative link: %q, %v", got, err)
	}
	writeFile(t, private, "payload", "worker data")
	if _, err := m.PrepareWarmInputs(ctx, tree, folders); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(private, "entry"))
	if err != nil || string(got) != "worker data" {
		t.Fatal("warm materialization did not preserve private copy")
	}
	got, err = os.ReadFile(filepath.Join(source, "payload"))
	if err != nil || string(got) != "operator data" {
		t.Fatal("worker changed operator folder")
	}
	paths, err := m.ChangedPaths(ctx, tree)
	if err != nil || len(paths) != 0 {
		t.Fatalf("copy entered Git capture: %v, %v", paths, err)
	}
	tree.SettledHead = commit
	if err := m.RemoveSettled(ctx, tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatal("settlement removed operator folder")
	}
}

func TestWarmCopyAndLinksRejectUnverifiedPaths(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	seed := prepare(t, m, project, project.InitialTip)
	writeFile(t, seed.Path, ".gitignore", "cache\n")
	commit := capture(t, m, seed, ".gitignore")
	runGit(t, m, project.Folder, "merge", "--ff-only", commit)
	source := filepath.Join(project.Folder, "cache")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", filepath.Join(source, "escape")); err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, commit)
	if _, err := m.PrepareWarmInputs(ctx, tree, []WarmFolder{{Path: "cache", Mode: "link"}}); !errors.Is(err, ErrPending) {
		t.Fatalf("unverified link was accepted: %v", err)
	}
	if _, err := m.PrepareWarmInputs(ctx, tree, []WarmFolder{{Path: "cache", Mode: "copy"}}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("escaping copy link was accepted: %v", err)
	}
	if _, err := m.PrepareWarmInputs(ctx, tree, []WarmFolder{{Path: ".git", Mode: "copy"}}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf(".git accepted: %v", err)
	}
}

func TestWarmCheckSetupFailureRevalidatesOnNextLease(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	setupErr := errors.New("warm folder cannot be linked")
	if _, release, err := m.AcquireCheck(ctx, project, project.InitialTip, func(tree Worktree) error {
		writeFile(t, tree.Path, "setup-output.txt", "disposable")
		return setupErr
	}); !errors.Is(err, setupErr) || release != nil {
		t.Fatalf("failed setup leased a process: %v", err)
	}
	tree, release, err := m.AcquireCheck(ctx, project, project.InitialTip)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree.Path, "setup-output.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed setup was reused without revalidation: %v", err)
	}
	if err := release(true); err != nil {
		t.Fatal(err)
	}
}

func TestWarmLinkDirectoryRuleExcludesOnlyVerifiedLink(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	seed := prepare(t, m, project, project.InitialTip)
	writeFile(t, seed.Path, ".gitignore", "assets/\n")
	commit := capture(t, m, seed, ".gitignore")
	runGit(t, m, project.Folder, "merge", "--ff-only", commit)
	input := filepath.Join(project.Folder, "assets")
	if err := os.Mkdir(input, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, input, "sample", "shared input")
	tree := prepare(t, m, project, commit)
	roots, err := m.PrepareWarmInputs(ctx, tree, []WarmFolder{{Path: "assets", Mode: "link"}}, true)
	if err != nil || len(roots) != 1 || roots[0] != input {
		t.Fatalf("owned link setup: %v, %v", roots, err)
	}
	if _, err := os.ReadFile(filepath.Join(tree.Path, "assets", "sample")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, tree.Path, "ordinary", "discovery")
	paths, err := m.ChangedPaths(ctx, tree)
	if err != nil || len(paths) != 1 || paths[0] != "ordinary" {
		t.Fatalf("expected only the ordinary change: %v, %v", paths, err)
	}
	if _, err := m.Capture(ctx, tree, []string{"assets"}, "must fail"); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("warm link was capturable: %v", err)
	}
	writeFile(t, tree.Path, ".gitignore", "")
	if _, err := m.ChangedPaths(ctx, tree); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("unignored warm link remained eligible: %v", err)
	}
}

func TestWarmCheckRejectsNewNestedLinkOnReuse(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	seed := prepare(t, m, project, project.InitialTip)
	writeFile(t, seed.Path, ".gitignore", "assets/\n")
	commit := capture(t, m, seed, ".gitignore")
	runGit(t, m, project.Folder, "merge", "--ff-only", commit)
	input := filepath.Join(project.Folder, "assets")
	if err := os.MkdirAll(filepath.Join(input, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	writeFile(t, root, "outside", "keep this")
	folders := []WarmFolder{{Path: "assets", Mode: "link"}}
	configure := func(tree Worktree) error {
		_, err := m.PrepareWarmInputs(ctx, tree, folders, true)
		return err
	}
	tree, release, err := m.AcquireCheck(ctx, project, commit, configure)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(true); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(input, "nested", "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	if _, release, err := m.AcquireCheck(ctx, project, commit, configure); !errors.Is(err, ErrUnsafe) || release != nil {
		t.Fatalf("reused a warm checkout after its source gained an escaping symlink: %v", err)
	}
	settled := tree
	settled.SettledHead = commit
	if err := m.RemoveSettledCheck(ctx, settled); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(escape); err != nil || target != outside {
		t.Fatalf("cleanup touched the source link: %q, %v", target, err)
	}
	if content, err := os.ReadFile(outside); err != nil || string(content) != "keep this" {
		t.Fatalf("cleanup touched the external target: %q, %v", content, err)
	}
}
