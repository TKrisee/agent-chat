package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func TestWarmInventoryListsIgnoredFolders(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	seed := prepare(t, m, project, project.InitialTip)
	gittest.Write(t, seed.Path, "web/tracked/keep.txt", "tracked")
	commit := capture(t, m, seed, "web/tracked/keep.txt")
	gittest.Git(t, project.Folder, "merge", "--ff-only", commit)
	gittest.Write(t, project.Folder, ".gitignore", "web/node_modules/\nweb/tracked/\nweb/credentials/\nignored/\nignored/child/\n")
	for _, name := range []string{"web/node_modules", "web/credentials", "ignored/child"} {
		if err = os.MkdirAll(filepath.Join(project.Folder, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Symlink("web", filepath.Join(project.Folder, "alias")); err != nil {
		t.Fatal(err)
	}
	got := m.WarmDirectoryCandidates(ctx, project)
	if want := []string{"ignored", "web/credentials", "web/node_modules"}; !slices.Equal(got, want) {
		t.Fatalf("warm candidates = %v, want %v", got, want)
	}
}
