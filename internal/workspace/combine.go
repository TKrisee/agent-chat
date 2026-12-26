package workspace

import (
	"context"
	"errors"
	"maps"
	"path"
	"strings"
)

// ConflictError is Git's conflict putting work onto the commit Onto. Paths
// are relative to the project, a submodule's under its path.
type ConflictError struct {
	Onto  string
	Paths []string
	marks map[string]string // the files with Git's conflict marks, by submodule path; "" is the project
}

func (e *ConflictError) Error() string {
	return "Git could not combine the changes; conflicts in " + strings.Join(e.Paths, ", ")
}

func (*ConflictError) Unwrap() error { return ErrConflict }

// Combine makes a part's work, the changes between base and next, one
// commit on onto. Nothing moves until the caller advances the project's
// private branch to it.
func (m *Manager) Combine(ctx context.Context, p Project, onto, base, next, subject string) (Integration, error) {
	commit, _, err := m.put(ctx, p, onto, base, next, nil, func(folder, files, parent string) (string, error) {
		return m.commitTree(ctx, folder, files, parent, subject)
	})
	return Integration{Worktree: Worktree{Base: onto, Project: p}, Commit: commit}, err
}

// put makes the changes between base and next one commit on onto, as
// `git cherry-pick` would, without a folder. A submodule's changes are
// combined in its own repository, where Git sees its files. They go onto the
// commit onto records for it, or the one onChild names.
func (m *Manager) put(ctx context.Context, p Project, onto, base, next string, onChild func(repo Project, base string) (string, error),
	commit func(folder, files, parent string) (string, error)) (string, []ChildDelivery, error) {
	conflict := &ConflictError{Onto: onto, marks: map[string]string{}}
	var children []ChildDelivery
	changed := map[string]string{}
	if len(p.Submodules) != 0 {
		old, err := m.boundLinks(ctx, p, base)
		if err != nil {
			return "", nil, err
		}
		links, err := m.boundLinks(ctx, p, next)
		if err != nil {
			return "", nil, err
		}
		current, err := m.boundLinks(ctx, p, onto)
		if err != nil {
			return "", nil, err
		}
		for _, sub := range p.Submodules {
			path, repo := sub.Path, sub.Repository
			child := ChildDelivery{Path: path, Repository: repo, Parent: current[path], Candidate: current[path]}
			if old[path] != links[path] {
				if onChild != nil {
					if child.Parent, err = onChild(repo, old[path]); err != nil {
						return "", nil, branchError(path, err)
					}
				}
				files, err := m.merge(ctx, repo.Folder, path, child.Parent, old[path], links[path], conflict)
				if err == nil && conflict.marks[path] == "" {
					child.Candidate, err = commit(repo.Folder, files, child.Parent)
					changed[path] = child.Candidate
				}
				if err != nil {
					return "", nil, branchError(path, err)
				}
			}
			children = append(children, child)
		}
		if !maps.Equal(old, links) {
			// The project's own merge leaves the submodules out.
			files, err := m.treeWithLinks(ctx, p.Folder, next, old)
			if err == nil {
				next, err = m.commitTree(ctx, p.Folder, files, base, "The project's own changes")
			}
			if err != nil {
				return "", nil, err
			}
		}
	}
	files, err := m.merge(ctx, p.Folder, "", onto, base, next, conflict)
	if err == nil && len(changed) != 0 {
		files, err = m.treeWithLinks(ctx, p.Folder, files, changed)
	}
	if err != nil {
		return "", nil, err
	}
	if len(conflict.Paths) != 0 {
		conflict.marks[""] = files
		return "", nil, conflict
	}
	candidate, err := commit(p.Folder, files, onto)
	return candidate, children, err
}

// merge returns the files of onto with the changes between base and next. In
// a conflict they hold Git's conflict marks, and conflict gets the paths.
func (m *Manager) merge(ctx context.Context, folder, prefix, onto, base, next string, conflict *ConflictError) (string, error) {
	out, err := m.git(ctx, folder, nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--merge-base="+base, onto, next)
	if err != nil && !exitCode(err, 1) {
		return "", err
	}
	entries := splitNUL(out)
	if err != nil {
		conflict.marks[prefix] = entries[0]
		for _, name := range entries[1:] {
			conflict.Paths = append(conflict.Paths, path.Join(prefix, name))
		}
	}
	return entries[0], nil
}

// commitTree commits files, a tree, on parent as the operator, without a
// folder. Files that are the parent's own need no commit.
func (m *Manager) commitTree(ctx context.Context, folder, files, parent, message string, options ...string) (string, error) {
	same, err := m.line(ctx, folder, "rev-parse", "--verify", "--end-of-options", parent+"^{tree}")
	if err != nil || same == files {
		return parent, err
	}
	return m.line(ctx, folder, append([]string{"commit-tree", files, "-p", parent, "-m", message}, options...)...)
}

// PrepareConflict sets up the folder in which a worker resolves a conflict:
// the commit the work goes onto, with the combined files and Git's conflict
// marks on top. Resolve commits the result.
func (m *Manager) PrepareConflict(ctx context.Context, p Project, conflict *ConflictError) (Integration, error) {
	checkout := Checkout{Project: p, Commit: conflict.Onto}
	for path := range conflict.marks {
		if path != "" {
			checkout.Submodules = append(checkout.Submodules, path)
		}
	}
	trees, err := m.PrepareFolders(ctx, []Checkout{checkout})
	if err != nil {
		return Integration{}, err
	}
	// The folder is new, so there is nothing in it to lose: with -m, Git would
	// refuse files that the dedup of large files replaced.
	_, err = m.gitIn(ctx, trees[0], nil, "read-tree", "--reset", "-u", "HEAD", conflict.marks[""])
	for _, child := range trees[0].Submodules {
		_, childErr := m.gitIn(ctx, child.Tree, nil, "read-tree", "--reset", "-u", "HEAD", conflict.marks[child.Path])
		err = errors.Join(err, childErr)
	}
	return Integration{Worktree: trees[0], Conflicts: conflict.Paths}, err
}

// Resolve commits a conflict a worker resolved. The worker only edits files.
func (m *Manager) Resolve(ctx context.Context, integration Integration, subject string) (Integration, error) {
	if len(integration.Conflicts) == 0 || integration.Commit != "" {
		return integration, ErrUnsafe
	}
	commit, err := m.Commit(ctx, integration.Worktree, subject)
	if err == nil {
		integration.Commit, integration.Conflicts = commit, nil
	}
	return integration, err
}

// apply runs a Git command that brings commits into the folder, such as
// merge, and returns the paths it conflicts in with ErrConflict.
func (m *Manager) apply(ctx context.Context, tree Worktree, command ...string) ([]string, error) {
	_, err := m.lineIn(ctx, tree, command...)
	if err == nil {
		return nil, nil
	}
	out, listErr := m.gitIn(ctx, tree, nil, "diff", "--ignore-submodules=dirty", "--name-only", "--diff-filter=U", "-z")
	if listErr != nil {
		return nil, listErr
	}
	if paths := splitNUL(out); len(paths) != 0 {
		return paths, ErrConflict
	}
	return nil, err
}
