// Package checkscratch makes the private temporary folder a check or an
// agent turn gets as its TMPDIR.
package checkscratch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Temp is a private temporary folder short enough for Unix socket paths.
type Temp struct {
	Path string
}

// Owner names the run folders of one data folder with a short hash of it,
// and removes the ones its earlier runs left: when the app starts, a run
// folder still there belongs to a run that ended without removing it. Eight
// hex characters keep another data folder's live runs, such as a preview's,
// apart (two collide 1 in 4 billion) and the paths short enough for sockets.
func Owner(dataDir string) (string, error) {
	sum := sha256.Sum256([]byte(dataDir))
	owner := hex.EncodeToString(sum[:4]) + "-"
	leftovers, err := filepath.Glob(filepath.Join(systemTemp(), "ac-"+owner+"*"))
	if err != nil {
		return "", err
	}
	var failure error
	for _, dir := range leftovers {
		failure = errors.Join(failure, RemoveAll(dir))
	}
	return owner, failure
}

// NewTemp makes a new run folder for owner in /tmp (the system temporary
// folder on Windows), because a project's own TMPDIR path can be too long
// for a socket.
func NewTemp(owner string) (*Temp, error) {
	dir, err := os.MkdirTemp(systemTemp(), "ac-"+owner)
	if err != nil {
		return nil, err
	}
	// Sandbox profiles name real paths: /tmp is a link on macOS.
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	return &Temp{Path: path}, nil
}

func systemTemp() string {
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	return "/tmp"
}

// Clear empties the folder, keeping it for the next turn.
func (t *Temp) Clear() error {
	entries, err := os.ReadDir(t.Path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := RemoveAll(filepath.Join(t.Path, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Close removes the folder and everything in it.
func (t *Temp) Close() error {
	return RemoveAll(t.Path)
}

// RemoveAll deletes path without following a link in it, also one a program
// still running puts there meanwhile.
func RemoveAll(path string) error {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer parent.Close()
	return RemoveIn(parent, filepath.Base(path))
}

// RemoveIn deletes path in root the same way. Package caches such as Go's
// module cache are read-only, so their folders are made writable first.
func RemoveIn(root *os.Root, path string) error {
	_ = fs.WalkDir(root.FS(), filepath.ToSlash(path), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = root.Chmod(path, 0o700)
		}
		return nil
	})
	return root.RemoveAll(path)
}
