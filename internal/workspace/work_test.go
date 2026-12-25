package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// A file that only looks touched, as after Git LFS shares its storage, is
// compared once and not written again: art can be gigabytes.
func TestACheckDoesNotWriteUnchangedFilesAgain(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{"art.bin": "pixels\n"})
	tree := prepare(t, m, attach(t, m, folder), "")
	art, touched := filepath.Join(tree.Path, "art.bin"), time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(art, touched, touched); err != nil {
		t.Fatal(err)
	}
	if err := m.Check(t.Context(), tree, "Part", func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(art); err != nil || !info.ModTime().Equal(touched) {
		t.Fatalf("the check wrote an unchanged file again: %v %v", info.ModTime(), err)
	}
}

// A check runs in the worker's folder on exactly the committed files.
// What it changes is undone, also in submodules, and build caches stay.
func TestACheckLeavesTheFolderAsCommitted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	gittest.SubmoduleParent(t, parent, "art", "audio")
	gittest.Commit(t, parent, gittest.Files{".gitignore": "Library/\n"})
	p := attach(t, m, parent)
	tree := prepare(t, m, p, "", "art", "audio")
	tree.Submodules[1].ReadOnly = true
	gittest.Write(t, tree.Path, "part.txt", "work\n")
	gittest.Write(t, tree.Path, "art/new.txt", "asset\n")
	scribble := func() {
		gittest.Write(t, tree.Path, "Library/cache", "built\n")
		gittest.Write(t, tree.Path, "part.txt", "rewritten\n")
		for _, folder := range []string{"", "art", "audio"} {
			gittest.Write(t, tree.Path, filepath.Join(folder, "output/report.txt"), "output\n")
		}
		gittest.Git(t, tree.Path, "init", "--quiet", "made-by-a-test")
	}
	expectCommitted := func() {
		t.Helper()
		expectFile(t, tree.Path, "part.txt", "work\n")
		expectFile(t, tree.Path, "art/new.txt", "asset\n")
		expectFile(t, tree.Path, "Library/cache", "built\n")
		for _, path := range []string{"output", "art/output", "audio/output", "made-by-a-test"} {
			if _, err := os.Lstat(filepath.Join(tree.Path, path)); !os.IsNotExist(err) {
				t.Fatalf("%s stayed after the check: %v", path, err)
			}
		}
	}
	var checked string
	failed := errors.New("the check failed")
	err := m.Check(ctx, tree, "Part", func(commit string) error {
		checked = commit
		expectIn(t, p.Folder, commit, "part.txt", "work")
		scribble()
		return failed
	})
	if diff, err := m.Diff(ctx, tree, checked); err != nil || !strings.Contains(string(diff), "+work\n") || !strings.Contains(string(diff), "+asset\n") {
		t.Fatalf("the diff doesn't show the work, in the submodule too: %v\n%s", err, diff)
	}
	if !errors.Is(err, failed) {
		t.Fatalf("the check's own error is lost: %v", err)
	}
	expectCommitted()
	if again, err := m.Commit(ctx, tree, "Part"); err != nil || again != checked {
		t.Fatalf("the checked files count as changed: %s, %s, %v", again, checked, err)
	}
	// The app was killed in the middle of a check: the next turn starts from
	// the committed files, not from what the check left.
	gittest.Write(t, tree.GitDir, "agentchat-check", "")
	scribble()
	if err := m.UndoCheck(ctx, tree); err != nil {
		t.Fatal(err)
	}
	expectCommitted()
	// Without a check in between, the worker's own unsaved edits stay.
	gittest.Write(t, tree.Path, "part.txt", "edited again\n")
	if err := m.UndoCheck(ctx, tree); err != nil {
		t.Fatal(err)
	}
	expectFile(t, tree.Path, "part.txt", "edited again\n")
}

// A worker's change in a submodule it may only read, or in one it didn't
// get, is refused by name, and goes through once it is undone.
func TestCommitRefusesSubmodulesTheWorkMayNotChange(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "art", "audio")
	tree := prepare(t, m, p, "", "art")
	tree.Submodules[0].ReadOnly = true
	gittest.Write(t, tree.Path, "part.txt", "work\n")
	for _, file := range []string{"art/new.txt", "audio/new.txt"} {
		gittest.Write(t, tree.Path, file, "asset\n")
		if _, err := m.Commit(t.Context(), tree, "Part"); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), filepath.Dir(file)) {
			t.Fatalf("%s: %v", file, err)
		}
		if err := os.Remove(filepath.Join(tree.Path, file)); err != nil {
			t.Fatal(err)
		}
	}
	capture(t, m, tree, "part.txt")
}

// Finished work is checked once more on newer commits in the part's own
// folder, where its build caches still are.
func TestPlaceMovesAFolderToOtherCommits(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	gittest.SubmoduleParent(t, parent, "art")
	gittest.Commit(t, parent, gittest.Files{".gitignore": "Library/\n"})
	p := attach(t, m, parent)
	tree := prepare(t, m, p, "", "art")
	gittest.Write(t, tree.Path, "art/new.txt", "asset\n")
	gittest.Write(t, tree.Path, "Library/cache", "built\n")
	d := prepareDelivery(t, m, p, p.InitialTip, integrate(t, m, p, capture(t, m, tree, "art/new.txt")).Commit)
	gittest.Commit(t, p.Folder, gittest.Files{"operator.txt": "operator\n"})
	gittest.Commit(t, filepath.Join(p.Folder, "art"), gittest.Files{"operator.txt": "art\n"})
	d = catchUp(t, m, p, d)
	if err := m.Place(t.Context(), tree, map[string]string{p.CommonDir: d.Candidate}); err != nil {
		t.Fatal(err)
	}
	expectFile(t, tree.Path, "operator.txt", "operator\n")
	expectFile(t, tree.Path, "art/operator.txt", "art\n")
	expectFile(t, tree.Path, "art/new.txt", "asset\n")
	expectFile(t, tree.Path, "Library/cache", "built\n")
	if status := gittest.Git(t, tree.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("the folder isn't at the commit: %s", status)
	}
}

// A worker gets what others finished meanwhile, under its own changes. What
// it makes of it is still combined as only its own work.
func TestUpdateBringsFinishedWorkIntoAFolder(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	gittest.SubmoduleParent(t, parent, "art")
	gittest.Commit(t, parent, gittest.Files{".gitignore": "Library/\n", "shared.txt": "old\n"})
	p := attach(t, m, parent)
	tree := prepare(t, m, p, "", "art")
	gittest.Write(t, tree.Path, "mine.txt", "mine\n")
	gittest.Write(t, tree.Path, "Library/cache", "built\n")
	if _, files, err := m.Update(t.Context(), tree, "Part"); err != nil || len(files) != 0 {
		t.Fatalf("nothing was finished: %v %v", files, err)
	}
	integratePart(t, m, p, gittest.Files{"shared.txt": "new\n", "art/theirs.txt": "asset\n"}, "art")
	tree, files, err := m.Update(t.Context(), tree, "Part")
	if err != nil || !slices.Equal(files, []string{"art", "shared.txt", "art/theirs.txt"}) {
		t.Fatalf("updated %v: %v", files, err)
	}
	expectFile(t, tree.Path, "shared.txt", "new\n")
	expectFile(t, tree.Path, "art/theirs.txt", "asset\n")
	expectFile(t, tree.Path, "mine.txt", "mine\n")
	expectFile(t, tree.Path, "Library/cache", "built\n")
	gittest.Write(t, tree.Path, "shared.txt", "newer\n")
	work := capture(t, m, tree, "mine.txt", "shared.txt")
	if changed, err := m.ChangedFiles(t.Context(), p, tree.Base, work); err != nil || len(changed) != 2 {
		t.Fatalf("the part's own work is %v: %v", changed, err)
	}
	integratePart(t, m, p, gittest.Files{"shared.txt": "other\n"})
	conflict := (*ConflictError)(nil)
	if _, _, err := m.Update(t.Context(), tree, "Part"); !errors.As(err, &conflict) || !slices.Equal(conflict.Paths, []string{"shared.txt"}) {
		t.Fatalf("a conflict wasn't reported: %v", err)
	}
	expectFile(t, tree.Path, "shared.txt", "newer\n")
}

// Both sides changed the same file of a submodule: the worker gets Git's
// conflict marks in the submodule and resolves them there.
func TestAWorkerResolvesAConflictInASubmodule(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "art", "audio")
	a, b := prepare(t, m, p, "", "art"), prepare(t, m, p, "", "art", "audio")
	gittest.Write(t, a.Path, "art/asset.txt", "first\n")
	gittest.Write(t, b.Path, "art/asset.txt", "second\n")
	gittest.Write(t, b.Path, "audio/new.txt", "sound\n")
	gittest.Write(t, b.Path, "readme.txt", "second\n")
	integrate(t, m, p, capture(t, m, a, "art/asset.txt"))
	_, err := combine(t, m, p, capture(t, m, b, "art/asset.txt", "audio/new.txt"))
	var conflict *ConflictError
	if !errors.As(err, &conflict) || strings.Join(conflict.Paths, ",") != "art/asset.txt" {
		t.Fatalf("conflict: %v", err)
	}
	resolving, err := m.PrepareConflict(t.Context(), p, conflict)
	if err != nil {
		t.Fatal(err)
	}
	if marked, _ := os.ReadFile(filepath.Join(resolving.Worktree.Path, "art/asset.txt")); !strings.Contains(string(marked), "<<<<<<<") {
		t.Fatalf("no conflict marks: %q", marked)
	}
	gittest.Write(t, resolving.Worktree.Path, "art/asset.txt", "both\n")
	resolved, err := m.Resolve(t.Context(), resolving, "Part B")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Advance(t.Context(), p, resolved.Worktree.Base, resolved.Commit); err != nil {
		t.Fatal(err)
	}
	deliver(t, m, p, prepareDelivery(t, m, p, p.InitialTip, resolved.Commit))
	expectFile(t, p.Folder, "art/asset.txt", "both\n")
	expectFile(t, p.Folder, "audio/new.txt", "sound\n")
	expectFile(t, p.Folder, "readme.txt", "second\n")
}
