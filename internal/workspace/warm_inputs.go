package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/TKrisee/slop-machine/internal/store"
)

// PrepareWarmInputs copies the operator's ignored warm folders, and any seed
// folders the Lead picked, into a worker copy, the way `cp -R` would.
// Folders already in the copy are left as they are.
func (m *Manager) PrepareWarmInputs(ctx context.Context, tree Worktree, folders []store.WarmFolder, seeds ...string) error {
	for _, folder := range folders {
		seeds = append(seeds, folder.Path)
	}
	for _, path := range seeds {
		dest := filepath.Join(tree.Path, path)
		if _, err := os.Lstat(dest); err == nil {
			continue
		}
		source := filepath.Join(tree.Project.Folder, path)
		if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := copyPath(ctx, source, tree.Path, path); err != nil {
			return err
		}
	}
	return nil
}

// ValidateWarmFolders accepts folders Git ignores in the project.
func (m *Manager) ValidateWarmFolders(ctx context.Context, project Project, folders []store.WarmFolder) error {
	for _, folder := range folders {
		if _, err := m.git(ctx, project.Folder, nil, "check-ignore", "--quiet", "--", folder.Path+"/"); err != nil {
			if exitCode(err, 1) {
				return fmt.Errorf("%w: warm folder %s must be Git-ignored", ErrUnsafe, folder.Path)
			}
			return err
		}
	}
	return nil
}

// copyPath copies a file or folder to a path in root, cloning file contents
// where the file system supports it. Links are copied as links, and none in
// root leads out of it.
func copyPath(ctx context.Context, from, root, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	dst, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := dst.MkdirAll(filepath.Dir(to), 0700); err != nil {
		return err
	}
	if !info.IsDir() {
		return copyEntry(from, dst, to, info)
	}
	return filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return copyEntry(path, dst, filepath.Join(to, rel), info)
	})
}

func copyEntry(from string, dst *os.Root, out string, info fs.FileInfo) error {
	switch {
	case info.IsDir():
		return dst.Mkdir(out, 0700|info.Mode().Perm())
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return dst.Symlink(target, out)
	case info.Mode().IsRegular():
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		defer in.Close()
		mode := 0600 | info.Mode().Perm()
		if cloneInto(in, dst, out) == nil {
			return dst.Chmod(out, mode)
		}
		return copyBytes(in, dst, out, mode)
	}
	return nil
}

// cloneFile makes name in destDir a copy-on-write clone of from, where the
// disk supports it. Tests replace it to stand for a disk that can't.
var cloneFile = cloneFileOnDisk

func cloneInto(in *os.File, dest *os.Root, path string) error {
	dir, err := dest.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return cloneFile(in, dir, filepath.Base(path))
}

func copyBytes(in *os.File, dest *os.Root, path string, mode fs.FileMode) error {
	out, err := dest.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
