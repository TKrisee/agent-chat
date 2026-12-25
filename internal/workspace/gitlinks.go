package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

// gitlinks reads trees, never URLs, remote configuration, or nested worktrees.
func (m *Manager) gitlinks(ctx context.Context, folder, commit string) (map[string]string, error) {
	if commit != "HEAD" && !objectID.MatchString(commit) {
		return nil, ErrUnsafe
	}
	out, err := m.git(ctx, folder, nil, "ls-tree", "-r", "-z", commit, "--")
	if err != nil {
		return nil, err
	}
	links := make(map[string]string)
	for _, entry := range splitNUL(out) {
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		header, path, ok := strings.Cut(entry, "\t")
		oid, valid := strings.CutPrefix(header, "160000 commit ")
		if !ok || !valid || !objectID.MatchString(oid) || !store.RepoPath(path) {
			return nil, ErrUnsafe
		}
		links[path] = oid
	}
	return links, nil
}

func (m *Manager) boundLinks(ctx context.Context, project Project, revision string) (map[string]string, error) {
	links, err := m.gitlinks(ctx, project.Folder, revision)
	if err != nil {
		return nil, err
	}
	if len(links) != len(project.Submodules) {
		return nil, fmt.Errorf("%w: the set of submodules changed", ErrStale)
	}
	for _, child := range project.Submodules {
		if links[child.Path] == "" {
			return nil, fmt.Errorf("%w: submodule %q moved or was removed", ErrStale, child.Path)
		}
	}
	return links, nil
}

// treeWithLinks is the files of base, a commit or a tree, with each
// submodule path in links recorded at its commit.
func (m *Manager) treeWithLinks(ctx context.Context, folder, base string, links map[string]string) (string, error) {
	tmp, err := os.MkdirTemp(m.root, "index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	run := gitRun{env: []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}}
	if _, err := execGit(ctx, folder, run, "read-tree", base); err != nil {
		return "", err
	}
	for path, commit := range links {
		if _, err := execGit(ctx, folder, run, "update-index", "--cacheinfo", "160000", commit, path); err != nil {
			return "", err
		}
	}
	out, err := execGit(ctx, folder, run, "write-tree")
	return strings.TrimSpace(string(out)), err
}
