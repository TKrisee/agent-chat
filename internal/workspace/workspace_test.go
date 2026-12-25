package workspace

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func testManager(t *testing.T) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	manager, err := New(filepath.Join(root, "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	return manager, root
}

// attach attaches an existing operator folder.
func attach(t *testing.T, m *Manager, folder string) Project {
	t.Helper()
	p, err := m.Attach(t.Context(), folder, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// submoduleProject attaches a folder whose children are submodules and
// returns the children's commits too.
func submoduleProject(t *testing.T, children ...string) (*Manager, Project, map[string]string) {
	t.Helper()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	pins := gittest.SubmoduleParent(t, parent, children...)
	return m, attach(t, m, parent), pins
}

func expectFile(t *testing.T, dir, file, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, want %q (%v)", file, got, want, err)
	}
}

// prepare sets up a worker's folder.
func prepare(t *testing.T, m *Manager, p Project, base string, submodules ...string) Worktree {
	t.Helper()
	if base == "" {
		var err error
		if base, err = m.InternalTip(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := m.PrepareWork(t.Context(), []Checkout{{Project: p, Commit: base, Submodules: submodules}})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// capture commits a worker's changes, which are in the files.
func capture(t *testing.T, m *Manager, tree Worktree, files ...string) string {
	t.Helper()
	commit, err := m.Commit(t.Context(), tree, "Part changes")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := m.ChangedFiles(t.Context(), tree.Project, tree.Base, commit)
	for _, file := range files {
		if err != nil || !slices.Contains(changed, file) {
			t.Fatalf("%s isn't among the committed files %v: %v", file, changed, err)
		}
	}
	return commit
}

// combine puts a worker's one commit onto the project's private tip.
func combine(t *testing.T, m *Manager, p Project, commit string) (Integration, error) {
	t.Helper()
	tip, err := m.InternalTip(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return m.Combine(t.Context(), p, tip, gittest.Git(t, p.Folder, "rev-parse", commit+"^"), commit, "Part")
}

func integrate(t *testing.T, m *Manager, p Project, commit string) Integration {
	t.Helper()
	result, err := combine(t, m, p, commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Advance(t.Context(), p, result.Worktree.Base, result.Commit); err != nil {
		t.Fatal(err)
	}
	return result
}

// integratePart is one worker's work: files written in a copy and combined
// onto the project's private tip. It returns the combined commit.
func integratePart(t *testing.T, m *Manager, p Project, files gittest.Files, submodules ...string) string {
	t.Helper()
	tree := prepare(t, m, p, "", submodules...)
	for name, body := range files {
		gittest.Write(t, tree.Path, name, body)
	}
	return integrate(t, m, p, capture(t, m, tree, slices.Sorted(maps.Keys(files))...)).Commit
}

// prepareDelivery prepares the delivery of the work from anchor to tip.
func prepareDelivery(t *testing.T, m *Manager, p Project, anchor, tip string) Delivery {
	t.Helper()
	d, err := m.PrepareDelivery(t.Context(), p, anchor, tip, "Milestone", nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// expectIn checks a file in a commit.
func expectIn(t *testing.T, folder, commit, file, want string) {
	t.Helper()
	if got := gittest.Git(t, folder, "show", commit+":"+file); got != want {
		t.Fatalf("%s in %s = %q, want %q", file, commit, got, want)
	}
}

// catchUp brings d up to date with the operator's branches.
func catchUp(t *testing.T, m *Manager, p Project, d Delivery) Delivery {
	t.Helper()
	again, err := m.CatchUp(t.Context(), p, d, "Milestone")
	if err != nil {
		t.Fatal(err)
	}
	return again
}

// clean removes all of the app's folders of p.
func clean(t *testing.T, m *Manager, p Project) {
	t.Helper()
	if err := m.CleanCopies(t.Context(), []Project{p}, "project-1", nil); err != nil {
		t.Fatal(err)
	}
}

// deliver runs Git's dry run and delivers d, then checks that Git shows it
// delivered.
func deliver(t *testing.T, m *Manager, p Project, d Delivery) {
	t.Helper()
	ctx := t.Context()
	if err := m.CheckDelivery(ctx, p, d); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if err := m.Deliver(ctx, p, d); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Delivered {
		t.Fatalf("delivery state = %q, %v", state, err)
	}
}

func TestDeliveryFromParallelPartsAndCrashRecovery(t *testing.T) {
	t.Parallel()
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
	gittest.Write(t, a.Path, "a.txt", "a\n")
	gittest.Write(t, b.Path, "b.txt", "b\n")
	first := integrate(t, m, p, capture(t, m, a, "a.txt"))
	second := integrate(t, m, p, capture(t, m, b, "b.txt"))
	if got := gittest.Git(t, p.Folder, "rev-parse", "HEAD"); got != p.InitialTip {
		t.Fatal("combining parts moved target")
	}
	if err := m.Advance(ctx, p, first.Worktree.Base, first.Commit); !errors.Is(err, ErrStale) {
		t.Fatalf("stale internal update: %v", err)
	}
	delivery := prepareDelivery(t, m, p, p.InitialTip, second.Commit)
	expectIn(t, p.Folder, delivery.Candidate, "a.txt", "a")
	expectIn(t, p.Folder, delivery.Candidate, "b.txt", "b")
	if got := gittest.Git(t, p.Folder, "rev-list", "--parents", "-1", delivery.Candidate); got != delivery.Candidate+" "+p.InitialTip {
		t.Fatalf("unexpected single-parent delivery: %s", got)
	}
	// An operator file the delivery would replace holds it; one the
	// delivery doesn't touch stays as it is and doesn't block.
	gittest.Write(t, p.Folder, "b.txt", "operator draft\n")
	var refused *DeliveryRefusedError
	if err := m.CheckDelivery(ctx, p, delivery); !errors.As(err, &refused) {
		t.Fatalf("overlapping delivery: %v", err)
	}
	if err := m.Deliver(ctx, p, delivery); !errors.As(err, &refused) {
		t.Fatalf("overlapping delivery: %v", err)
	}
	expectFile(t, p.Folder, "b.txt", "operator draft\n")
	if err := os.Remove(filepath.Join(p.Folder, "b.txt")); err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, p.Folder, "untouched", "operator draft\n")
	deliver(t, m, p, delivery)
	expectFile(t, p.Folder, "untouched", "operator draft\n")
	if err := os.Remove(filepath.Join(p.Folder, "untouched")); err != nil {
		t.Fatal(err)
	}
	expectFile(t, p.Folder, "a.txt", "a\n")
	expectFile(t, p.Folder, "b.txt", "b\n")
	if got := gittest.Git(t, p.Folder, "rev-list", "--count", p.InitialTip+"..HEAD"); got != "1" {
		t.Fatalf("delivery moved %s commits", got)
	}

	gittest.Commit(t, p.Folder, gittest.Files{"operator.txt": "operator change\n"})

	// Recovery must work with a fresh manager and durable delivery coordinates,
	// even when the target has advanced since publication.
	fresh, err := New(m.root)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := fresh.DeliveryState(ctx, p, delivery); err != nil || state != Delivered {
		t.Fatalf("delivered: %q %v", state, err)
	}

	third := prepare(t, m, p, "")
	gittest.Write(t, third.Path, "a.txt", "later change\n")
	last := integrate(t, m, p, capture(t, m, third, "a.txt"))
	followUp := catchUp(t, m, p, prepareDelivery(t, m, p, second.Commit, last.Commit))
	deliver(t, m, p, followUp)
	expectFile(t, p.Folder, "a.txt", "later change\n")
	expectFile(t, p.Folder, "operator.txt", "operator change\n")
	clean(t, m, p)
	expectNoCopies(t, m, p)
}

func TestAWorkerResolvesAConflictInAFolderOfItsOwn(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	ctx := t.Context()
	p, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	before := prepare(t, m, p, "")
	gittest.Write(t, before.Path, "old.txt", "replaced later\n")
	integrate(t, m, p, capture(t, m, before, "old.txt"))
	a, b := prepare(t, m, p, ""), prepare(t, m, p, "")
	gittest.Write(t, a.Path, "same.txt", "first\n")
	gittest.Write(t, b.Path, "same.txt", "second\n")
	if err := os.Remove(filepath.Join(b.Path, "old.txt")); err != nil {
		t.Fatal(err)
	}
	first := integrate(t, m, p, capture(t, m, a, "same.txt"))
	_, err = combine(t, m, p, capture(t, m, b, "same.txt", "old.txt"))
	var conflict *ConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, ErrConflict) || !slices.Equal(conflict.Paths, []string{"same.txt"}) || conflict.Onto != first.Commit {
		t.Fatalf("expected a conflict: %+v", err)
	}
	second, err := m.PrepareConflict(ctx, p, conflict)
	if err != nil || !slices.Equal(second.Conflicts, conflict.Paths) {
		t.Fatalf("conflict folder: %+v %v", second, err)
	}
	if marked, _ := os.ReadFile(filepath.Join(second.Worktree.Path, "same.txt")); !strings.Contains(string(marked), "<<<<<<<") || !strings.Contains(string(marked), "second") {
		t.Fatalf("the worker doesn't see both sides: %q", marked)
	}
	if current, err := m.InternalTip(ctx, p); err != nil || current != first.Commit {
		t.Fatalf("conflict changed integration ref: %s %v", current, err)
	}
	gittest.Write(t, second.Worktree.Path, "same.txt", "first\nsecond\n")
	second, err = m.Resolve(ctx, second, "Resolve part")
	if err != nil || second.Commit == "" {
		t.Fatalf("resolve: %+v %v", second, err)
	}
	if err := m.Advance(ctx, p, second.Worktree.Base, second.Commit); err != nil {
		t.Fatal(err)
	}
	expectIn(t, p.Folder, second.Commit, "same.txt", "first\nsecond")
	if left := gittest.Git(t, p.Folder, "ls-tree", "--name-only", second.Commit); strings.Contains(left, "old.txt") {
		t.Fatalf("the file the part deleted is back: %s", left)
	}
	clean(t, m, p)
	if _, err := os.Stat(filepath.Join(p.Folder, ".git")); err != nil {
		t.Fatalf("cleanup touched the operator's folder: %v", err)
	}
	delivery := prepareDelivery(t, m, p, p.InitialTip, second.Commit)
	gittest.Git(t, p.Folder, "commit", "--allow-empty", "-m", "Operator advanced target")
	if state, err := m.DeliveryState(ctx, p, delivery); err != nil || state != Moved {
		t.Fatalf("stale delivery: %q %v", state, err)
	}
	if err := m.Deliver(ctx, p, delivery); !errors.Is(err, ErrStale) {
		t.Fatalf("stale delivery: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.Folder, "same.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale publish modified operator checkout: %v", err)
	}
}

func TestAuthorizedExistingCheckoutDeliveryAndRefRecovery(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	ctx := t.Context()
	folder := filepath.Join(root, "named-existing")
	gittest.Repo(t, folder, gittest.Files{"readme.txt": "start\n"})
	gittest.Git(t, folder, "switch", "--quiet", "-c", "operator")
	before := gittest.Commit(t, folder, gittest.Files{"owned.txt": "keep this\n"})
	internalAbs := filepath.Join(folder, ".git", "hooks")
	if err := os.MkdirAll(internalAbs, 0700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(internalAbs, "post-merge")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch hook-ran\n"), 0700); err != nil {
		t.Fatal(err)
	}
	named := attach(t, m, folder)
	if named.AppCreated || named.InitialTip != before || named.TargetRef != "refs/heads/operator" {
		t.Fatalf("unexpected existing repository record: %+v", named)
	}

	aliasPath := filepath.Join(root, "named-alias")
	if err := os.Symlink(folder, aliasPath); err != nil {
		t.Fatal(err)
	}
	alias, err := m.InspectExisting(ctx, aliasPath)
	if err != nil || alias.Folder != named.Folder || alias.CommonDir != named.CommonDir {
		t.Fatalf("filesystem alias changed identity: %+v %v", alias, err)
	}
	linkedPath := filepath.Join(root, "another-linked-checkout")
	gittest.Git(t, folder, "worktree", "add", "--detach", linkedPath, before)
	linked, err := m.InspectExisting(ctx, linkedPath)
	if err != nil || linked.Folder == named.Folder || linked.CommonDir != named.CommonDir {
		t.Fatalf("linked alias did not preserve common identity: %+v %v", linked, err)
	}

	part := integratePart(t, m, named, gittest.Files{"addition.txt": "checked new contents\n"})
	candidate := prepareDelivery(t, m, named, before, part)
	gittest.Git(t, folder, "switch", "-c", "not-the-target")
	if err := m.Deliver(ctx, named, candidate); !errors.Is(err, ErrPending) {
		t.Fatalf("changed checkout branch delivered: %v", err)
	}
	if got := gittest.Git(t, folder, "rev-parse", "HEAD"); got != before {
		t.Fatal("wrong checkout was modified")
	}
	gittest.Git(t, folder, "switch", "operator")
	gittest.Write(t, folder, "addition.txt", "preserve me\n")
	var refused *DeliveryRefusedError
	if err := m.CheckDelivery(ctx, named, candidate); !errors.As(err, &refused) {
		t.Fatalf("overlapping checkout was accepted: %v", err)
	}
	expectFile(t, folder, "addition.txt", "preserve me\n")
	if err := os.Remove(filepath.Join(folder, "addition.txt")); err != nil {
		t.Fatal(err)
	} // synthetic fixture only
	deliver(t, m, named, candidate)
	if got := gittest.Git(t, folder, "rev-list", "--parents", "-1", "HEAD"); got != candidate.Candidate+" "+before {
		t.Fatalf("existing delivery did not preserve original parent: %s", got)
	}
	expectFile(t, folder, "owned.txt", "keep this\n")
	expectFile(t, folder, "addition.txt", "checked new contents\n")
	// Delivery is the operator's own Git: their post-merge hook runs.
	if _, err := os.Stat(filepath.Join(folder, "hook-ran")); err != nil {
		t.Fatalf("operator hook did not run: %v", err)
	}
	if got := gittest.Git(t, linkedPath, "rev-parse", "HEAD"); got != before {
		t.Fatal("unrelated linked checkout moved")
	}
}

func TestAppCommitsSkipTheOperatorsCommitHooks(t *testing.T) {
	t.Parallel()
	m, p, _ := checkedMilestone(t, "milestone.txt")
	ctx := t.Context()
	hooks := filepath.Join(p.CommonDir, "hooks")
	if err := os.MkdirAll(hooks, 0700); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\ngrep -qE '^PROJ-[0-9]+' \"$1\" || { echo 'commit message needs a ticket' >&2; exit 1; }\n"
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(hook), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, p.Folder, "config", "core.hooksPath", hooks)
	if _, err := m.line(ctx, p.Folder, "commit", "--allow-empty", "-m", "No ticket"); err == nil {
		t.Fatal("the operator's hook does not run in their folder")
	}
	tip, err := m.InternalTip(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	part := integratePart(t, m, p, gittest.Files{"part.txt": "part\n"})
	if _, err := m.PrepareDelivery(ctx, p, tip, part, "Checked milestone", nil); err != nil {
		t.Fatalf("the app's delivery commit ran the operator's hook: %v", err)
	}
}
