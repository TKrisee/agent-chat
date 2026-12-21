package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testManager(t *testing.T) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	manager, err := New(filepath.Join(root, "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	return manager, root
}

func writeFile(t *testing.T, dir, file, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func expectFile(t *testing.T, dir, file, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, want %q (%v)", file, got, want, err)
	}
}

func runGit(t *testing.T, m *Manager, dir string, args ...string) string {
	t.Helper()
	out, err := m.line(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func prepare(t *testing.T, m *Manager, p Project, base string) Worktree {
	t.Helper()
	tree, err := m.Prepare(t.Context(), p, base)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func capture(t *testing.T, m *Manager, tree Worktree, paths ...string) string {
	t.Helper()
	commit, err := m.Capture(t.Context(), tree, paths, "Part changes")
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

func integrate(t *testing.T, m *Manager, p Project, commit string) Integration {
	t.Helper()
	result, err := m.Combine(t.Context(), p, commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Advance(t.Context(), p, result.Worktree.Base, result.Commit); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestDeliveryFromParallelPartsAndCrashRecovery(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	p, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	a := prepare(t, m, p, "")
	b := prepare(t, m, p, "")
	if a.Path == b.Path || a.Base != p.InitialTip || b.Base != p.InitialTip {
		t.Fatalf("unexpected worker worktree bases: %+v %+v", a, b)
	}
	writeFile(t, a.Path, "a.txt", "a\n")
	writeFile(t, b.Path, "b.txt", "b\n")
	first := integrate(t, m, p, capture(t, m, a, "a.txt"))
	second := integrate(t, m, p, capture(t, m, b, "b.txt"))
	if got := runGit(t, m, p.Folder, "rev-parse", "HEAD"); got != p.InitialTip {
		t.Fatal("combining parts moved target")
	}
	if err := m.Advance(ctx, p, first.Worktree.Base, first.Commit); !errors.Is(err, ErrStale) {
		t.Fatalf("stale internal update: %v", err)
	}
	delivery, err := m.PrepareDelivery(ctx, p, p.InitialTip, second.Commit, "Milestone one")
	if err != nil {
		t.Fatal(err)
	}
	expectFile(t, delivery.Worktree.Path, "a.txt", "a\n")
	expectFile(t, delivery.Worktree.Path, "b.txt", "b\n")
	if got := runGit(t, m, delivery.Worktree.Path, "rev-list", "--parents", "-1", "HEAD"); got != delivery.Candidate+" "+p.InitialTip {
		t.Fatalf("unexpected single-parent delivery: %s", got)
	}
	writeFile(t, p.Folder, "untouched", "operator draft\n")
	if out, err := m.Publish(ctx, p, delivery); err != nil || out.Status != Pending {
		t.Fatalf("dirty publish: %+v %v", out, err)
	}
	expectFile(t, p.Folder, "untouched", "operator draft\n")
	if err := os.Remove(filepath.Join(p.Folder, "untouched")); err != nil {
		t.Fatal(err)
	}
	if out, err := m.Publish(ctx, p, delivery); err != nil || out.Status != Published {
		t.Fatalf("publish: %+v %v", out, err)
	}
	expectFile(t, p.Folder, "a.txt", "a\n")
	expectFile(t, p.Folder, "b.txt", "b\n")
	if got := runGit(t, m, p.Folder, "rev-list", "--count", p.InitialTip+"..HEAD"); got != "1" {
		t.Fatalf("delivery moved %s commits", got)
	}

	writeFile(t, p.Folder, "operator.txt", "operator change\n")
	runGit(t, m, p.Folder, "add", "--", "operator.txt")
	runGit(t, m, p.Folder, "commit", "-m", "Intervening operator commit")

	// Recovery must work with a fresh manager and durable delivery coordinates,
	// even when the target has advanced since publication.
	fresh, err := New(m.root)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if out, err := fresh.Recover(ctx, p, delivery); err != nil || out.Status != Published {
		t.Fatalf("recover: %+v %v", out, err)
	}

	third := prepare(t, m, p, "")
	writeFile(t, third.Path, "a.txt", "later change\n")
	last := integrate(t, m, p, capture(t, m, third, "a.txt"))
	followUp, err := m.PrepareDelivery(ctx, p, second.Commit, last.Commit, "Milestone two")
	if err != nil {
		t.Fatal(err)
	}
	expectFile(t, followUp.Worktree.Path, "operator.txt", "operator change\n")
	if out, err := m.Publish(ctx, p, followUp); err != nil || out.Status != Published {
		t.Fatalf("follow-up publish: %+v %v", out, err)
	}
	expectFile(t, p.Folder, "a.txt", "later change\n")
	expectFile(t, p.Folder, "operator.txt", "operator change\n")
	for _, tree := range []Worktree{a, b, first.Worktree, second.Worktree, delivery.Worktree, third, last.Worktree, followUp.Worktree} {
		if err := m.Remove(ctx, tree); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConflictsAndExplicitScratchOwnership(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	p, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := prepare(t, m, p, ""), prepare(t, m, p, "")
	writeFile(t, a.Path, "same.txt", "first\n")
	writeFile(t, b.Path, "same.txt", "second\n")
	first := integrate(t, m, p, capture(t, m, a, "same.txt"))
	second, err := m.Combine(ctx, p, capture(t, m, b, "same.txt"))
	if !errors.Is(err, ErrConflict) || len(second.Conflicts) != 1 || second.Conflicts[0] != "same.txt" {
		t.Fatalf("expected scratch-only conflict: %+v %v", second, err)
	}
	if current, err := m.InternalTip(ctx, p); err != nil || current != first.Commit {
		t.Fatalf("conflict changed integration ref: %s %v", current, err)
	}
	if err := m.Remove(ctx, second.Worktree); !errors.Is(err, ErrPending) {
		t.Fatalf("unresolved worktree was removed: %v", err)
	}
	writeFile(t, second.Worktree.Path, "same.txt", "first\nsecond\n")
	second, err = m.Resolve(ctx, second, "Resolve part")
	if err != nil || second.Commit == "" {
		t.Fatalf("resolve: %+v %v", second, err)
	}
	if err := m.Advance(ctx, p, second.Worktree.Base, second.Commit); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, Worktree{Path: p.Folder, Base: p.InitialTip, Project: p}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("operator checkout was accepted for cleanup: %v", err)
	}
	delivery, err := m.PrepareDelivery(ctx, p, p.InitialTip, second.Commit, "Pending")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, m, p.Folder, "commit", "--allow-empty", "-m", "Operator advanced target")
	if out, err := m.Publish(ctx, p, delivery); err != nil || out.Status != Pending {
		t.Fatalf("stale publish: %+v %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(p.Folder, "same.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale publish modified operator checkout: %v", err)
	}
}

func TestExistingUnbornRepoDoesNotCaptureFiles(t *testing.T) {
	m, root := testManager(t)
	folder := filepath.Join(root, "operator")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, m, folder, "init", "--initial-branch=starting", "--template=")
	writeFile(t, folder, "draft.txt", "uncommitted draft\n")
	p, err := m.Attach(t.Context(), folder)
	if err != nil {
		t.Fatal(err)
	}
	if p.TargetRef != "refs/heads/starting" || p.InitialTip == "" {
		t.Fatalf("unexpected attached project: %+v", p)
	}
	if got := runGit(t, m, folder, "ls-tree", "--name-only", p.InitialTip); got != "" {
		t.Fatalf("private bootstrap captured operator files: %q", got)
	}
	if _, err := m.targetTip(t.Context(), p); !errors.Is(err, ErrPending) {
		t.Fatalf("unborn checkout became a delivery target: %v", err)
	}
	expectFile(t, folder, "draft.txt", "uncommitted draft\n")
	if _, err := m.Attach(context.Background(), folder); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("existing private integration ref was not protected: %v", err)
	}
}

func TestRejectedCredentialLeavesUsableScratchAndNoCommit(t *testing.T) {
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, "")
	writeFile(t, tree.Path, "candidate.txt", "-----BEGIN PRIVATE KEY-----\nsynthetic only\n")
	if _, err := m.Capture(t.Context(), tree, []string{"candidate.txt"}, "Reject"); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("credential-like contents were accepted: %v", err)
	}
	expectFile(t, tree.Path, "candidate.txt", "-----BEGIN PRIVATE KEY-----\nsynthetic only\n")
	if head := runGit(t, m, tree.Path, "rev-parse", "HEAD"); head != tree.Base {
		t.Fatal("rejected capture created a commit")
	}
	writeFile(t, tree.Path, "candidate.txt", "approved content\n")
	commit := capture(t, m, tree, "candidate.txt")
	if commit == tree.Base {
		t.Fatal("corrected capture did not create a commit")
	}
}

func TestAppScratchCannotEnterPartCommits(t *testing.T) {
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, "")
	writeFile(t, tree.Path, "project.txt", "keep me\n")
	for _, name := range []string{".agentchat-worker-one", ".agentchat-prepare-two", ".agentchat-check-three"} {
		if err := os.Mkdir(filepath.Join(tree.Path, name), 0700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(tree.Path, name), "runtime", "transient\n")
		if _, err := m.Capture(t.Context(), tree, []string{filepath.Join(name, "runtime")}, "Invalid capture"); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("allowed app scratch %q in explicit capture: %v", name, err)
		}
	}
	paths, err := m.ChangedPaths(t.Context(), tree)
	if err != nil || len(paths) != 1 || paths[0] != "project.txt" {
		t.Fatalf("changed paths included app scratch: %v %v", paths, err)
	}
	if found, err := m.HasRuntimeScratch(t.Context(), tree); err != nil || !found {
		t.Fatalf("leftover scratch was hidden from ownership check: %v %v", found, err)
	}
	commit := capture(t, m, tree, paths...)
	if got := runGit(t, m, tree.Path, "ls-tree", "-r", "--name-only", commit); got != "project.txt" {
		t.Fatalf("unexpected committed paths: %s", got)
	}
}

func TestSettledCleanupOnlyRemovesRecordedUnchangedWorktree(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	p, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	clean := prepare(t, m, p, "")
	clean.SettledHead = clean.Base
	if err := m.RemoveSettled(ctx, clean); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveSettled(ctx, clean); err != nil {
		t.Fatalf("cleanup retry: %v", err)
	}
	changed := prepare(t, m, p, "")
	changed.SettledHead = changed.Base
	runGit(t, m, changed.Path, "commit", "--allow-empty", "-m", "Changed after settlement")
	if err := m.RemoveSettled(ctx, changed); !errors.Is(err, ErrStale) {
		t.Fatalf("removed changed HEAD: %v", err)
	}
	expect := prepare(t, m, p, "")
	expect.SettledHead = expect.Base
	expect.Identity = "not-the-original-directory"
	if err := m.RemoveSettled(ctx, expect); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("accepted replacement scratch identity: %v", err)
	}
	ignored := prepare(t, m, p, "")
	writeFile(t, ignored.Path, ".gitignore", "scratch.bin\n")
	ignored.SettledHead = capture(t, m, ignored, ".gitignore")
	writeFile(t, ignored.Path, "scratch.bin", "unknown contents\n")
	if err := m.RemoveSettled(ctx, ignored); !errors.Is(err, ErrPending) {
		t.Fatalf("removed changed ignored content: %v", err)
	}
	expectFile(t, ignored.Path, "scratch.bin", "unknown contents\n")
	if ok, err := m.HasIgnoredOutputs(ctx, ignored); err != nil || !ok {
		t.Fatalf("ignored worker output was not recognized: %t, %v", ok, err)
	}
	writeFile(t, ignored.Path, "unexpected.txt", "nonignored output\n")
	if ok, err := m.HasIgnoredOutputs(ctx, ignored); err != nil || ok {
		t.Fatalf("unexpected output was classified as ignored only: %t, %v", ok, err)
	}
	if err := m.RemoveSettled(ctx, ignored); !errors.Is(err, ErrPending) {
		t.Fatalf("removed unexpected output: %v", err)
	}

	empty := prepare(t, m, p, "")
	writeFile(t, empty.Path, ".gitignore", "provider/cache/\n")
	empty.SettledHead = capture(t, m, empty, ".gitignore")
	if err := os.MkdirAll(filepath.Join(empty.Path, "provider", "cache"), 0700); err != nil {
		t.Fatal(err)
	}
	if keep, err := m.HasIgnoredOutputs(ctx, empty); err != nil || keep {
		t.Fatalf("empty ignored directory would retain the whole worker checkout: %t, %v", keep, err)
	}
	if err := m.RemoveSettled(ctx, empty); err != nil {
		t.Fatalf("old queued settlement could not remove empty ignored directories: %v", err)
	}
	if _, err := os.Stat(empty.Path); !os.IsNotExist(err) {
		t.Fatalf("old settled checkout still exists: %v", err)
	}

	missing := prepare(t, m, p, "")
	missing.SettledHead = missing.Base
	if err := os.RemoveAll(missing.Path); err != nil {
		t.Fatal(err)
	} // synthetic fixture only
	if err := m.RemoveSettled(ctx, missing); err != nil {
		t.Fatal(err)
	}
	list := runGit(t, m, p.Folder, "worktree", "list", "--porcelain")
	if strings.Contains(list, "worktree "+missing.Path) || !strings.Contains(list, "worktree "+changed.Path) {
		t.Fatalf("wrong Git registration removed: %q", list)
	}
}

func TestManagerKnowsWhichHooksDirectoryToClose(t *testing.T) {
	manager, root := testManager(t)
	neighbor := filepath.Join(root, "scratch", "hooks-unowned")
	if err := os.Mkdir(neighbor, 0700); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(neighbor); err != nil {
		t.Fatalf("deleted neighboring hook directory: %v", err)
	}
	if _, err := os.Stat(manager.hooks); !os.IsNotExist(err) {
		t.Fatalf("manager's own hook directory remains: %v", err)
	}
}

func TestAuthorizedExistingCheckoutDeliveryAndRefRecovery(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	folder := filepath.Join(root, "named-existing")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, m, folder, "init", "--initial-branch=operator", "--template=")
	writeFile(t, folder, "owned.txt", "keep this\n")
	runGit(t, m, folder, "add", "--", "owned.txt")
	runGit(t, m, folder, "commit", "-m", "Operator starting point")
	before := runGit(t, m, folder, "rev-parse", "HEAD")
	internalAbs := filepath.Join(folder, ".git", "hooks")
	if err := os.MkdirAll(internalAbs, 0700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(internalAbs, "post-merge")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch would-run-hook\n"), 0700); err != nil {
		t.Fatal(err)
	}
	named, err := m.PlanAttachment(ctx, folder, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if named.AppCreated || named.InitialTip != before || named.TargetRef != "refs/heads/operator" || named.CommonIdentity == "" {
		t.Fatalf("unexpected existing repository record: %+v", named)
	}
	if _, err := m.InternalTip(ctx, named); err == nil {
		t.Fatal("read-only plan created its private ref")
	}
	if err := m.AttachExisting(ctx, named); err != nil {
		t.Fatal(err)
	}
	if err := m.AttachExisting(ctx, named); err != nil {
		t.Fatalf("logged attachment replay failed: %v", err)
	}
	unowned := named
	unowned.AttachmentID = strings.Repeat("b", 64)
	if err := m.AttachExisting(ctx, unowned); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("adopted someone else's private ref: %v", err)
	}

	aliasPath := filepath.Join(root, "named-alias")
	if err := os.Symlink(folder, aliasPath); err != nil {
		t.Fatal(err)
	}
	alias, err := m.InspectExisting(ctx, aliasPath)
	if err != nil || alias.Folder != named.Folder || alias.CommonIdentity != named.CommonIdentity {
		t.Fatalf("filesystem alias changed identity: %+v %v", alias, err)
	}
	linkedPath := filepath.Join(root, "another-linked-checkout")
	runGit(t, m, folder, "worktree", "add", "--detach", linkedPath, before)
	linked, err := m.InspectExisting(ctx, linkedPath)
	if err != nil || linked.Folder == named.Folder || linked.CommonDir != named.CommonDir || linked.CommonIdentity != named.CommonIdentity {
		t.Fatalf("linked alias did not preserve common identity: %+v %v", linked, err)
	}

	worker := prepare(t, m, named, "")
	writeFile(t, worker.Path, "addition.txt", "checked new contents\n")
	part := integrate(t, m, named, capture(t, m, worker, "addition.txt"))
	candidate, err := m.PrepareDelivery(ctx, named, before, part.Commit, "Add verified file")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, m, folder, "switch", "-c", "not-the-target")
	if out, err := m.Publish(ctx, named, candidate); err != nil || out.Status != Pending {
		t.Fatalf("changed checkout branch published: %+v %v", out, err)
	}
	if got := runGit(t, m, folder, "rev-parse", "HEAD"); got != before {
		t.Fatal("wrong checkout was modified")
	}
	runGit(t, m, folder, "switch", "operator")
	runGit(t, m, folder, "update-index", "--assume-unchanged", "--", "owned.txt")
	if out, err := m.Publish(ctx, named, candidate); err != nil || out.Status != Pending {
		t.Fatalf("masked operator index was accepted: %+v %v", out, err)
	}
	runGit(t, m, folder, "update-index", "--no-assume-unchanged", "--", "owned.txt")
	writeFile(t, folder, "operator-draft", "preserve me\n")
	if out, err := m.Publish(ctx, named, candidate); err != nil || out.Status != Pending {
		t.Fatalf("dirty checkout was accepted: %+v %v", out, err)
	}
	expectFile(t, folder, "operator-draft", "preserve me\n")
	if err := os.Remove(filepath.Join(folder, "operator-draft")); err != nil {
		t.Fatal(err)
	} // synthetic fixture only
	if out, err := m.Publish(ctx, named, candidate); err != nil || out.Status != Published {
		t.Fatalf("authorized clean operator checkout not delivered: %+v %v", out, err)
	}
	if got := runGit(t, m, folder, "rev-list", "--parents", "-1", "HEAD"); got != candidate.Candidate+" "+before {
		t.Fatalf("existing delivery did not preserve original parent: %s", got)
	}
	expectFile(t, folder, "owned.txt", "keep this\n")
	expectFile(t, folder, "addition.txt", "checked new contents\n")
	if _, err := os.Stat(filepath.Join(folder, "would-run-hook")); !os.IsNotExist(err) {
		t.Fatalf("operator hook executed: %v", err)
	}
	if got := runGit(t, m, linkedPath, "rev-parse", "HEAD"); got != before {
		t.Fatal("unrelated linked checkout moved")
	}
}
