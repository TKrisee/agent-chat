package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestWarmFolderIsCopiedWhenTheDiskCannotClone(t *testing.T) {
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "parent"))
	if err != nil {
		t.Fatal(err)
	}
	base := gittest.Commit(t, project.Folder, gittest.Files{".gitignore": "cache/\n"})
	gittest.Write(t, project.Folder, "cache/fixture", "cache data\n")
	tree := prepare(t, m, project, base)
	clone := cloneFile
	cloneFile = func(*os.File, *os.File, string) error { return errors.New("no copy-on-write here") }
	t.Cleanup(func() { cloneFile = clone })
	if err := m.PrepareWarmInputs(t.Context(), tree, []store.WarmFolder{{Path: "cache"}}); err != nil {
		t.Fatal(err)
	}
	expectFile(t, tree.Path, "cache/fixture", "cache data\n")
}
