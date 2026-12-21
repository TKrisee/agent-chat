package workspace

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type emptyIgnoredDir struct {
	name         string
	info, parent os.FileInfo
}

// Find only ignored directories Git lists explicitly. Inspect all of them
// before removal, and reject files, symlinks, mounts and nonempty directories.
func emptyIgnoredDirs(root *os.Root, status []byte) ([]emptyIgnoredDir, bool, error) {
	parent, err := root.Stat(".")
	if err != nil {
		return nil, false, err
	}
	device, ok := parent.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, false, ErrUnsafe
	}
	var dirs []emptyIgnoredDir
	for _, entry := range splitNUL(status) {
		name, ignored := strings.CutPrefix(entry, "!! ")
		name, directory := strings.CutSuffix(name, "/")
		if !ignored || !directory || !filepath.IsLocal(name) || name == "." {
			return nil, false, nil
		}
		var info os.FileInfo
		for prefix := name; prefix != "."; prefix = filepath.Dir(prefix) {
			current, err := root.Lstat(prefix)
			if err != nil {
				return nil, false, err
			}
			stat, ok := current.Sys().(*syscall.Stat_t)
			if !ok || !current.IsDir() || stat.Dev != device.Dev {
				return nil, false, nil
			}
			if prefix == name {
				info = current
			}
		}
		dir, err := root.Open(name)
		if err != nil {
			return nil, false, err
		}
		actual, statErr := dir.Stat()
		if statErr != nil || !os.SameFile(info, actual) {
			_ = dir.Close()
			return nil, false, ErrStale
		}
		names, readErr := dir.Readdirnames(1)
		_ = dir.Close()
		if len(names) != 0 {
			return nil, false, nil
		}
		if !errors.Is(readErr, io.EOF) {
			return nil, false, readErr
		}
		originalParent := parent
		if filepath.Dir(name) != "." {
			originalParent, err = root.Lstat(filepath.Dir(name))
			if err != nil || !originalParent.IsDir() {
				return nil, false, ErrStale
			}
		}
		dirs = append(dirs, emptyIgnoredDir{name, info, originalParent})
	}
	return dirs, len(dirs) != 0, nil
}

func removeEmptyIgnoredDir(root *os.Root, entry emptyIgnoredDir) error {
	parentName := filepath.Dir(entry.name)
	expected, err := root.Lstat(parentName)
	if err != nil || !expected.IsDir() || !os.SameFile(entry.parent, expected) {
		return ErrStale
	}
	parent, err := root.Open(parentName)
	if err != nil {
		return err
	}
	defer parent.Close()
	open, err := parent.Stat()
	if err != nil || !os.SameFile(expected, open) {
		return ErrStale
	}
	current, err := root.Lstat(entry.name)
	if err != nil || !current.IsDir() || !os.SameFile(entry.info, current) {
		return ErrStale
	}
	return rmdirAt(parent, filepath.Base(entry.name))
}
