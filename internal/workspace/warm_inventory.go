package workspace

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

var warmInventoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,79}$`)

// WarmDirectoryCandidates lists ignored directories up to one parent deep.
// Execution still validates each selected folder against the index.
func (m *Manager) WarmDirectoryCandidates(ctx context.Context, project Project) []string {
	if m == nil || project.Folder == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	actual, err := canonicalDir(project.Folder)
	if err != nil || actual != project.Folder {
		return nil
	}
	root, err := os.OpenRoot(actual)
	if err != nil {
		return nil
	}
	defer root.Close()
	top, err := root.Open(".")
	if err != nil {
		return nil
	}
	parents := warmInventoryChildren(top, 256)
	top.Close()
	paths, err := m.ignoredWarmInventory(ctx, actual, parents)
	if err != nil {
		return nil
	}
	var nested []string
	inspected := 0
	for _, parent := range parents {
		if ctx.Err() != nil || inspected == 16 {
			break
		}
		if slices.Contains(paths, parent) {
			continue
		}
		child, err := root.OpenFile(parent, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		if err != nil {
			continue
		}
		inspected++
		for _, name := range warmInventoryChildren(child, 16) {
			nested = append(nested, filepath.Join(parent, name))
		}
		child.Close()
	}
	ignored, err := m.ignoredWarmInventory(ctx, actual, nested)
	if err != nil {
		return nil
	}
	paths = append(paths, ignored...)
	if len(paths) == 0 {
		return nil
	}

	tracked, err := m.git(ctx, actual, nil, append([]string{"ls-tree", "--name-only", "-z", "HEAD", "--"}, paths...)...)
	if err != nil {
		return nil
	}
	blocked := splitNUL(tracked)
	staged, err := m.git(ctx, actual, nil, append([]string{"diff", "--cached", "--no-renames", "--name-only", "--diff-filter=AM", "-z", "--"}, paths...)...)
	if err != nil {
		return nil
	}
	blocked = append(blocked, splitNUL(staged)...)
	paths = slices.DeleteFunc(paths, func(name string) bool {
		return slices.ContainsFunc(blocked, func(entry string) bool { return entry == name || strings.HasPrefix(entry, name+"/") })
	})
	slices.Sort(paths)
	if len(paths) > 24 {
		paths = paths[:24]
	}
	return paths
}

func warmInventoryChildren(dir *os.File, limit int) []string {
	entries, _ := dir.ReadDir(limit)
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() || !warmInventoryName.MatchString(entry.Name()) {
			continue
		}
		name := strings.ToLower(entry.Name())
		if strings.Contains(name, "secret") || strings.Contains(name, "credential") || strings.Contains(name, "token") || strings.Contains(name, "password") || name == "env" || name == "keys" {
			continue
		}
		paths = append(paths, entry.Name())
	}
	slices.Sort(paths)
	return paths
}

func (m *Manager) ignoredWarmInventory(ctx context.Context, root string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	input := strings.Join(paths, "/\x00") + "/\x00"
	out, err := m.git(ctx, root, []byte(input), "check-ignore", "--stdin", "-z")
	if exitCode(err, 1) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ignored := splitNUL(out)
	for i := range ignored {
		ignored[i] = strings.TrimSuffix(ignored[i], "/")
	}
	return ignored, nil
}
