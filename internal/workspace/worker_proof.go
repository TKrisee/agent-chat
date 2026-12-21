package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CommitTree returns the content tree of one exact commit in the verified repo.
func (m *Manager) CommitTree(ctx context.Context, project Project, commit string) (string, error) {
	if !objectID.MatchString(commit) {
		return "", ErrUnsafe
	}
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	resolved, err := m.resolve(ctx, project.Folder, commit)
	if err != nil || resolved != commit {
		return "", ErrStale
	}
	tree, err := m.line(ctx, project.Folder, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
	if err == nil && !objectID.MatchString(tree) {
		return "", ErrUnsafe
	}
	return tree, err
}

// ProspectiveTree records precisely the tracked and unignored result Capture
// would stage. Its private index never modifies the worker's real index.
func (m *Manager) ProspectiveTree(ctx context.Context, tree Worktree) (string, error) {
	head, err := m.WorktreeHead(ctx, tree)
	if err != nil {
		return "", err
	}
	if head != tree.Base {
		return "", ErrStale
	}
	staged, err := m.git(ctx, tree.Path, nil, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", err
	}
	if len(staged) != 0 {
		return "", fmt.Errorf("%w: scratch index already contains staged changes", ErrUnsafe)
	}
	paths, err := m.ChangedPaths(ctx, tree)
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(m.root, "proof-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	if _, err := m.gitAtIndex(ctx, tree.Path, index, nil, "read-tree", head); err != nil {
		return "", err
	}
	if len(paths) > 0 {
		if err := m.stageAtIndex(ctx, tree, paths, index); err != nil {
			return "", err
		}
	}
	out, err := m.gitAtIndex(ctx, tree.Path, index, nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

// HasIgnoredOutputs identifies a checkout that strict removal would reject
// only because it contains ignored outputs. Other changes still block cleanup.
func (m *Manager) HasIgnoredOutputs(ctx context.Context, tree Worktree) (bool, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return false, err
	}
	out, err := m.settlementStatus(ctx, tree)
	if err != nil {
		return false, err
	}
	for _, entry := range splitNUL(out) {
		if !strings.HasPrefix(entry, "!! ") {
			return false, nil
		}
	}
	if len(out) == 0 {
		return false, nil
	}
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return false, err
	}
	defer root.Close()
	_, emptyOnly, err := emptyIgnoredDirs(root, out)
	return !emptyOnly, err
}

// SnapshotCommit freezes a live worker checkout for a read-only reviewer
// without touching the worker's index or HEAD. It returns the checkout's head
// when there are no pending edits, or a dangling commit on top of it that
// holds exactly the tracked and unignored result Capture would stage.
func (m *Manager) SnapshotCommit(ctx context.Context, tree Worktree) (commit string, pending bool, err error) {
	head, err := m.WorktreeHead(ctx, tree)
	if err != nil {
		return "", false, err
	}
	prospective, err := m.ProspectiveTree(ctx, tree)
	if err != nil {
		return head, false, err
	}
	if !objectID.MatchString(prospective) {
		return head, false, ErrUnsafe
	}
	base, err := m.line(ctx, tree.Path, "rev-parse", "--verify", "--end-of-options", head+"^{tree}")
	if err != nil {
		return head, false, err
	}
	if base == prospective {
		return head, false, nil
	}
	commit, err = m.line(ctx, tree.Path, "commit-tree", prospective, "-p", head, "-m", "Agent Chat consultation snapshot")
	if err != nil || !objectID.MatchString(commit) {
		return head, false, errors.Join(ErrUnsafe, err)
	}
	return commit, true, nil
}
