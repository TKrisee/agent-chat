package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func TestAWorkerGetsOnlyItsSelectedSubmodules(t *testing.T) {
	t.Parallel()
	m, project, pins := submoduleProject(t, "art", "unused")
	parent := project.Folder
	if len(project.Submodules) != 2 {
		t.Fatalf("attached submodules: %+v", project.Submodules)
	}
	tree, err := m.PrepareWork(t.Context(), []Checkout{{Project: project, Commit: project.InitialTip, Submodules: []string{"art"}}})
	if err != nil || len(tree.Submodules) != 1 {
		t.Fatalf("checkout: %v", err)
	}
	child := tree.Submodules[0]
	if child.Tree.Base != pins["art"] || child.Tree.Project.CommonDir != project.Submodules[0].Repository.CommonDir {
		t.Fatal("wrong pin, store identity or materialization receipt")
	}
	if _, err := os.Lstat(filepath.Join(tree.Path, "unused", ".git")); !os.IsNotExist(err) {
		t.Fatal("unselected child materialized")
	}
	gittest.Write(t, child.Tree.Path, "asset.txt", "worker\n")
	expectFile(t, filepath.Join(parent, "art"), "asset.txt", "original\n")
	capture(t, m, tree, "art/asset.txt")
	clean(t, m, project)
	expectNoCopies(t, m, project)
	expectFile(t, filepath.Join(parent, "art"), "asset.txt", "original\n")
}

func TestSubmoduleAttachmentValidatesOperationsInitializationAndDetachedPin(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"uninitialized", "detached"} {
		t.Run(state, func(t *testing.T) {
			m, root := testManager(t)
			parent := filepath.Join(root, "parent")
			pins := gittest.SubmoduleParent(t, parent, "art")
			child := filepath.Join(parent, "art")
			switch state {
			case "uninitialized":
				if err := os.Rename(child, child+"-moved"); err != nil {
					t.Fatal(err)
				}
			case "detached":
				gittest.Git(t, child, "switch", "--detach", pins["art"])
			}
			project, err := m.Attach(t.Context(), parent, strings.Repeat("a", 64))
			if state == "detached" {
				if err != nil || len(project.Submodules) != 1 || project.Submodules[0].Repository.TargetRef != "" {
					t.Fatalf("detached pin was not accepted read-only: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), `submodule "art"`) {
				t.Fatalf("unsafe submodule missing specific pause: %v", err)
			}
		})
	}
}

func TestWarmSeedIsCopiedAndRemovedWithTheCopy(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "parent"))
	if err != nil {
		t.Fatal(err)
	}
	base := gittest.Commit(t, project.Folder, gittest.Files{".gitignore": "cache/\n"})
	gittest.Write(t, project.Folder, "cache/fixture", "cache data\n")
	tree := prepare(t, m, project, base)
	if err := m.PrepareWarmInputs(t.Context(), tree, nil, "cache"); err != nil {
		t.Fatal(err)
	}
	expectFile(t, tree.Path, "cache/fixture", "cache data\n")
	gittest.Write(t, tree.Path, "cache/fixture", "changed\n")
	expectFile(t, project.Folder, "cache/fixture", "cache data\n")
	clean(t, m, project)
	expectNoCopies(t, m, project)
}

// Remove takes the project's pin out of each submodule along with the
// integration ref, so no ref of the app's stays behind in a child repository.
func TestRestoreImportDeletesTheSubmodulePins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, _ := submoduleProject(t, "art")
	parent := p.Folder
	child := filepath.Join(parent, "art")
	w := prepare(t, m, p, p.InitialTip, "art")
	gittest.Write(t, w.Path, "art/new.txt", "milestone\n")
	integrate(t, m, p, capture(t, m, w, "art/new.txt"))
	pins := func() string {
		return gittest.Git(t, child, "for-each-ref", "--format=%(refname)", "refs/agentchat/")
	}
	if pins() == "" {
		t.Fatal("the integrated child commit has no pin in the submodule")
	}
	if err := m.Finish(w); err != nil {
		t.Fatal(err)
	}
	clean(t, m, p)
	if _, _, err := m.RestoreImport(ctx, p, "slop-machine-backup", nil); err != nil {
		t.Fatal(err)
	}
	if left := pins(); left != "" {
		t.Fatalf("Remove left the app's refs in the submodule: %s", left)
	}
}

// Remove puts a submodule that was detached at import back on its import
// commit with what it has locally, its own changes saved on the backup
// branch. Its remote can't be reached: Remove never needs it.
func TestRestoreImportPutsADetachedSubmoduleBackOffline(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	pins := gittest.SubmoduleParent(t, parent, "art")
	child := filepath.Join(parent, "art")
	gittest.Git(t, child, "switch", "--quiet", "--detach")
	gittest.Git(t, parent, "config", "submodule.art.url", "https://example.invalid/art")
	p := attach(t, m, parent)
	gittest.Write(t, child, "asset.txt", "operator edit\n")
	gittest.Git(t, child, "commit", "--quiet", "-am", "Operator art")
	gittest.Write(t, child, "sketch.txt", "untracked\n")
	if _, _, err := m.RestoreImport(ctx, p, "slop-machine-backup", nil); err != nil {
		t.Fatal(err)
	}
	if head := gittest.Git(t, child, "rev-parse", "HEAD"); head != pins["art"] {
		t.Fatalf("the submodule is at %s, want its import commit %s", head, pins["art"])
	}
	if status := gittest.Git(t, child, "status", "--porcelain"); status != "" {
		t.Fatalf("the submodule isn't clean: %q", status)
	}
	if found, left, err := m.PutBackUncommitted(ctx, p, "slop-machine-backup"); err != nil || !found || len(left) != 0 {
		t.Fatalf("PutBackUncommitted = %v, %q, %v", found, left, err)
	}
	if status := gittest.Git(t, child, "status", "--porcelain"); status != "?? sketch.txt" {
		t.Fatalf("only the file that wasn't committed belongs in the submodule: %q", status)
	}
	for file, want := range map[string]string{"asset.txt": "operator edit", "sketch.txt": "untracked"} {
		if got := gittest.Git(t, child, "show", "slop-machine-backup:"+file); got != want {
			t.Fatalf("backup %s = %q, want %q", file, got, want)
		}
	}
}
