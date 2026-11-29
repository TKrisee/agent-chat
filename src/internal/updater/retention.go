package updater

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const inventoryFile = ".agentchat-inventory"

// inventory covers every directory and regular file; links or special files make a bundle ineligible.
func inventory(root string) (string, error) {
	var entries []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		if rel == inventoryFile {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		name := base64.RawStdEncoding.EncodeToString([]byte(filepath.ToSlash(rel)))
		if info.IsDir() {
			entries = append(entries, "d "+name)
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("nonregular payload entry")
		}
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		h := sha256.New()
		_, e = io.Copy(h, f)
		closeErr := f.Close()
		if e != nil {
			return e
		}
		if closeErr != nil {
			return closeErr
		}
		entries = append(entries, fmt.Sprintf("f %s %o %x", name, info.Mode().Perm(), h.Sum(nil)))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(entries)
	return strings.Join(entries, "\n") + "\n", nil
}

// Remove only inventoried regular files and then empty inventoried directories.
// New entries are never removed, and keep the bundle directory nonempty.
func removeInventoried(rootPath, saved string) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	var files, dirs []string
	for _, line := range strings.Split(strings.TrimSuffix(saved, "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 && len(fields) != 4 {
			return fmt.Errorf("invalid inventory")
		}
		b, err := base64.RawStdEncoding.DecodeString(fields[1])
		if err != nil {
			return err
		}
		name := filepath.FromSlash(string(b))
		if name == "." || !filepath.IsLocal(name) || name == inventoryFile {
			return fmt.Errorf("invalid inventory path")
		}
		switch {
		case fields[0] == "d" && len(fields) == 2:
			dirs = append(dirs, name)
		case fields[0] == "f" && len(fields) == 4:
			files = append(files, line)
		default:
			return fmt.Errorf("invalid inventory entry")
		}
	}
	for _, line := range files {
		fields := strings.Fields(line)
		b, _ := base64.RawStdEncoding.DecodeString(fields[1])
		name := filepath.FromSlash(string(b))
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("payload changed: %s", name)
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			f.Close()
			return fmt.Errorf("payload changed: %s", name)
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		if fmt.Sprintf("%o", info.Mode().Perm()) != fields[2] || fmt.Sprintf("%x", h.Sum(nil)) != fields[3] {
			return fmt.Errorf("payload changed: %s", name)
		}
		current, err := root.Lstat(name)
		if err != nil || !os.SameFile(info, current) {
			return fmt.Errorf("payload changed: %s", name)
		}
		if err = root.Remove(name); err != nil {
			return err
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, name := range dirs {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if err := root.Remove(inventoryFile); err != nil {
		return err
	}
	// Windows cannot remove a directory while our own Root handle is open.
	if err := root.Close(); err != nil {
		return err
	}
	return os.Remove(rootPath)
}

// retainVersions runs only after the launcher has committed the target and cleared its request.
// Unmarked, modified, symlinked and failed/interrupted bundles are never removed.
func (h *Handler) retainVersions() error {
	if h.Root == "" || !versionPattern.MatchString(h.Version) {
		return nil
	}
	active, e := os.ReadFile(filepath.Join(h.Root, "active-version"))
	if e != nil || strings.TrimSpace(string(active)) != h.Version {
		return nil
	}
	if _, e = os.Lstat(filepath.Join(h.Root, "update-request")); !os.IsNotExist(e) {
		return nil
	}
	b, e := os.ReadFile(filepath.Join(h.Root, "previous-version"))
	if e != nil {
		return nil
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 || fields[0] != h.Version || !versionPattern.MatchString(fields[1]) || fields[1] == fields[0] {
		return nil
	}
	dir := filepath.Join(h.Root, "versions")
	rootInfo, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("versions root is not a directory")
	}
	entries, e := os.ReadDir(dir)
	if e != nil {
		return e
	}
	for _, entry := range entries {
		name := entry.Name()
		if !versionPattern.MatchString(name) || name == fields[0] || name == fields[1] || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		target := filepath.Join(dir, name)
		marker, e := os.Lstat(filepath.Join(target, inventoryFile))
		if e != nil || !marker.Mode().IsRegular() {
			continue
		}
		saved, e := os.ReadFile(filepath.Join(target, inventoryFile))
		if e != nil {
			continue
		}
		got, e := inventory(target)
		if e != nil || string(saved) != got {
			continue
		}
		if e = removeInventoried(target, string(saved)); e != nil {
			return e
		}
	}
	return nil
}

// StartRetention waits through launcher trial; failure never prevents startup.
func (h *Handler) StartRetention(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.mu.Lock()
				committed := h.status().Committed
				if committed && h.state != "draining" && h.state != "restarting" {
					if err := h.retainVersions(); err != nil {
						log.Printf("version retention: %v", err)
					}
					h.mu.Unlock()
					return
				}
				h.mu.Unlock()
			}
		}
	}()
}
