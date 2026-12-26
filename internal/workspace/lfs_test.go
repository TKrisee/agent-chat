package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func requireGitLFS(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
}

// lfsPointer is the pointer git-lfs committed for name.
func lfsPointer(t *testing.T, dir, name string) string {
	t.Helper()
	pointer := gittest.Git(t, dir, "cat-file", "blob", "HEAD:"+name)
	if !strings.HasPrefix(pointer, "version https://git-lfs.github.com/spec/v1") {
		t.Fatalf("git-lfs did not store a pointer: %q", pointer)
	}
	return pointer
}

// lfsProject attaches a folder with asset as a Git LFS file, the lfs filter
// named in the .gitattributes of its own folder.
func lfsProject(t *testing.T, asset string) (*Manager, Project) {
	t.Helper()
	m, root := testManager(t)
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{asset: "original map",
		filepath.Join(filepath.Dir(asset), ".gitattributes"): "*.asset filter=lfs diff=lfs merge=lfs -text\n"})
	lfsPointer(t, folder, asset)
	return m, attach(t, m, folder)
}

// The folder for a conflict gets the part's large files too, although their
// dedup makes Git take the ones already there for changed.
func TestAConflictComesWithThePartsLFSFiles(t *testing.T) {
	t.Parallel()
	requireGitLFS(t)
	m, p := lfsProject(t, "map.asset")
	a, b := prepare(t, m, p, ""), prepare(t, m, p, "")
	gittest.Write(t, a.Path, "notes.txt", "first\n")
	gittest.Write(t, b.Path, "notes.txt", "second\n")
	gittest.Write(t, b.Path, "map.asset", "bigger map")
	integrate(t, m, p, capture(t, m, a, "notes.txt"))
	_, err := combine(t, m, p, capture(t, m, b, "map.asset", "notes.txt"))
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("conflict: %v", err)
	}
	resolving, err := m.PrepareConflict(t.Context(), p, conflict)
	if err != nil {
		t.Fatal(err)
	}
	expectFile(t, resolving.Worktree.Path, "map.asset", "bigger map")
}

func TestLFSFilesReachWorkersAndAreDeliveredByGitLFS(t *testing.T) {
	t.Parallel()
	requireGitLFS(t)
	m, p := lfsProject(t, "map.asset")
	worker := prepare(t, m, p, "")
	expectFile(t, worker.Path, "map.asset", "original map")
	gittest.Write(t, worker.Path, "map.asset", "bigger map")
	commit := capture(t, m, worker, "map.asset")
	lfsPointer(t, worker.Path, "map.asset")
	expectFile(t, worker.Path, "map.asset", "bigger map")
	part := integrate(t, m, p, commit)
	d := prepareDelivery(t, m, p, p.InitialTip, part.Commit)
	deliver(t, m, p, d)
	expectFile(t, p.Folder, "map.asset", "bigger map")
}

// A missing large file refuses delivery whichever .gitattributes names the
// lfs filter, the root one or one in a subfolder.
func TestMissingLFSObjectStopsDeliveryBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	requireGitLFS(t)
	for _, asset := range []string{"map.asset", "levels/one/map.asset"} {
		t.Run(asset, func(t *testing.T) { missingLFSObjectStopsDelivery(t, asset) })
	}
}

func missingLFSObjectStopsDelivery(t *testing.T, asset string) {
	m, p := lfsProject(t, asset)
	ctx := t.Context()
	part := integratePart(t, m, p, gittest.Files{asset: "lost map"})
	d := prepareDelivery(t, m, p, p.InitialTip, part)
	common := gittest.Git(t, p.Folder, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err := os.Rename(filepath.Join(common, "lfs", "objects"), filepath.Join(common, "lfs", "hidden")); err != nil {
		t.Fatal(err)
	}
	var refused *DeliveryRefusedError
	if err := m.CheckDelivery(ctx, p, d); !errors.As(err, &refused) || !strings.Contains(refused.Detail, asset) {
		t.Fatalf("missing LFS object did not refuse delivery: %v", err)
	}
	if tip := gittest.Git(t, p.Folder, "rev-parse", "HEAD"); tip != p.InitialTip {
		t.Fatal("delivery moved the branch without its large files")
	}
	expectFile(t, p.Folder, asset, "original map")
}

// A copy that can't be made, here because a large file is missing, leaves
// nothing behind.
func TestAFailedCopyLeavesNothing(t *testing.T) {
	t.Parallel()
	requireGitLFS(t)
	m, p := lfsProject(t, "map.asset")
	common := gittest.Git(t, p.Folder, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err := os.Rename(filepath.Join(common, "lfs", "objects"), filepath.Join(common, "lfs", "hidden")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(t.Context(), p, ""); err == nil {
		t.Fatal("a copy without its large files was made")
	}
	expectNoCopies(t, m, p)
}
