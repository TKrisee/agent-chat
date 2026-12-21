package checks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func (e *Executor) cacheDirectory(name string) (string, error) {
	path := filepath.Join(e.config.DataDir, "cache", name)
	actual, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if actual != path {
		return "", errors.New("offline cache path must not use symlinks")
	}
	info, err := os.Stat(actual)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return "", errors.New("offline cache must be an app-owned directory")
	}
	return actual, nil
}

func copyOfflineCache(ctx context.Context, source, target string) error {
	const maxBytes int64 = 512 << 20
	const maxFiles = 32768
	var total int64
	var count int
	return filepath.WalkDir(source, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == source {
			return nil
		}
		count++
		if count > maxFiles {
			return errors.New("offline npm cache exceeds file limit")
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		if d.IsDir() {
			return os.Mkdir(destination, 0700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("offline npm cache contains an unsupported file")
		}
		if info.Size() > maxBytes-total {
			return errors.New("offline npm cache exceeds byte limit")
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		n, err := io.Copy(output, io.LimitReader(input, maxBytes-total+1))
		total += n
		if closeErr := output.Close(); err == nil {
			err = closeErr
		}
		if total > maxBytes {
			return errors.New("offline npm cache exceeds byte limit")
		}
		return err
	})
}

// removePreparation owns stage and its Go module cache. Go can make unpacked
// module directories read-only. Restore only directory owner permissions in
// that app-created cache, without traversing symlinks, before removing it.
func removePreparation(stage string) error {
	modules := filepath.Join(stage, "modules")
	return errors.Join(makeDirectoriesRemovable(modules), os.RemoveAll(stage))
}

func makeDirectoriesRemovable(root string) error {
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0700)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// cleanupCheckDirectory verifies the directory still belongs to the check
// before changing permissions or removing it. An unexpected replacement
// leaves evidence in place and invalidates the check.
func cleanupCheckDirectory(path string, owned os.FileInfo, result *Result, runErr *error) {
	current, err := os.Lstat(path)
	if err == nil {
		if !current.IsDir() || !os.SameFile(owned, current) {
			err = errors.New("directory identity changed")
		} else {
			err = errors.Join(makeDirectoriesRemovable(path), os.RemoveAll(path))
		}
	}
	if err != nil {
		result.Passed = false
		*runErr = errors.Join(*runErr, fmt.Errorf("quarantine check worktree: clean %s: %w", path, err))
	}
}
