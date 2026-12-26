package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Check commits the folder's work and has run check that commit right there,
// with the folder's build caches. The commit is what later gets combined and
// delivered. Afterwards the folder is as committed again.
func (m *Manager) Check(ctx context.Context, tree Worktree, subject string, run func(commit string) error) error {
	commit, err := m.Commit(ctx, tree, subject)
	if err != nil {
		return err
	}
	if err := os.WriteFile(checkMark(tree), nil, 0o600); err != nil {
		return err
	}
	return errors.Join(run(commit), m.Restore(context.WithoutCancel(ctx), tree))
}

// checkMark is there while a check runs in the folder.
func checkMark(tree Worktree) string { return filepath.Join(tree.GitDir, "agentchat-check") }

// UndoCheck restores a folder that is used again if the app was stopped in the
// middle of a check in it.
func (m *Manager) UndoCheck(ctx context.Context, tree Worktree) error {
	if _, err := os.Lstat(checkMark(tree)); err != nil {
		return nil
	}
	return m.Restore(ctx, tree)
}

// Restore puts the folder and its submodules back to their last commit. Files
// Git ignores stay: they are the build caches.
func (m *Manager) Restore(ctx context.Context, tree Worktree) error {
	if err := m.PointGit(tree); err != nil {
		return err
	}
	for _, t := range tree.repositories() {
		if _, err := m.gitIn(ctx, t, nil, "reset", "--quiet", "--hard"); err != nil {
			return err
		}
		if _, err := m.gitIn(ctx, t, nil, "clean", "--quiet", "-ffd"); err != nil {
			return err
		}
	}
	if err := os.Remove(checkMark(tree)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Place moves a finished part's folder and its siblings to other commits,
// by repository, for its check to run once more. Its build caches stay.
func (m *Manager) Place(ctx context.Context, tree Worktree, commits map[string]string) error {
	for _, member := range append([]Worktree{tree}, tree.Siblings...) {
		commit := commits[member.Project.CommonDir]
		if _, err := m.gitIn(ctx, member, nil, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
			return err
		}
		if len(member.Submodules) == 0 {
			continue
		}
		links, err := m.gitlinks(ctx, member.Project.Folder, commit)
		if err != nil {
			return err
		}
		for _, child := range member.Submodules {
			if _, err := m.gitIn(ctx, child.Tree, nil, "checkout", "--quiet", "--force", "--detach", links[child.Path]); err != nil {
				return err
			}
		}
	}
	return m.Restore(ctx, tree)
}

// Update brings into a worker's folder what was combined since its work
// began, with the work itself on top, and lists the files that differ. A
// conflict with the work leaves the folder as it is.
func (m *Manager) Update(ctx context.Context, tree Worktree, subject string) (Worktree, []string, error) {
	var files []string
	tree.Siblings = slices.Clone(tree.Siblings)
	base, commits, folders := tree.Base, map[string]string{}, []*Worktree{&tree}
	for i := range tree.Siblings {
		folders = append(folders, &tree.Siblings[i])
	}
	for _, folder := range folders {
		tip, err := m.InternalTip(ctx, folder.Project)
		if err != nil {
			return tree, nil, err
		}
		changed, err := m.ChangedFiles(ctx, folder.Project, folder.Base, tip)
		if err != nil {
			return tree, nil, err
		}
		folder.Base, commits[folder.Project.CommonDir], files = tip, tip, append(files, changed...)
	}
	if len(files) == 0 {
		return tree, nil, nil
	}
	work, err := m.Commit(ctx, tree, subject)
	if err != nil {
		return tree, nil, err
	}
	combined, err := m.Combine(ctx, tree.Project, tree.Base, base, work, subject)
	if err != nil {
		return tree, nil, err
	}
	commits[tree.Project.CommonDir] = combined.Commit
	return tree, files, m.Place(context.WithoutCancel(ctx), tree, commits) // never half of it
}

// Commit commits every change in the folder that Git doesn't ignore,
// submodules first, since the project records their commits. A merge in
// progress there is concluded. It returns the folder's last commit when
// nothing changed since.
func (m *Manager) Commit(ctx context.Context, tree Worktree, subject string) (string, error) {
	paths, unstaged, err := m.ownChanges(ctx, tree)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		_, gone := os.Lstat(filepath.Join(tree.Path, path))
		switch {
		case ownRepository(path):
			return "", fmt.Errorf("%w: %s is a Git repository of its own, so its files can't be committed. The project already has its repository. Remove that folder and set it up again without Git: with the tool's own option for that, such as --disable-git, or by hand", ErrUnsafe, path)
		case len(tree.Project.Submodules) != 0 && strings.EqualFold(path, ".gitmodules"):
			return "", fmt.Errorf("%w: changing submodule definitions is not supported", ErrUnsafe)
		case strings.EqualFold(path, ".lfsconfig"): // agents can't change where Git LFS sends large files
			return "", fmt.Errorf("%w: .lfsconfig says where Git LFS sends large files, and agents can't change that, so it wasn't committed. Leave it out of the change", ErrUnsafe)
		case gone == nil && secretFileName(path):
			return "", fmt.Errorf("%w: %q looks like a file with passwords or keys, so it wasn't committed. Leave it out of the change, or commit a template such as .env.example instead", ErrUnsafe, path)
		}
	}
	for _, sub := range tree.Project.Submodules {
		at := slices.IndexFunc(tree.Submodules, func(c SubmoduleCheckout) bool { return c.Path == sub.Path })
		if at < 0 {
			if files, _ := os.ReadDir(filepath.Join(tree.Path, sub.Path)); slices.ContainsFunc(files, func(file os.DirEntry) bool { return file.Name() != ".git" }) {
				return "", fmt.Errorf("%w: submodule %q isn't part of this work, so the files put there can't be committed. Remove them", ErrUnsafe, sub.Path)
			}
			continue
		}
		child := tree.Submodules[at]
		if child.ReadOnly {
			files, _, err := m.ownChanges(ctx, child.Tree)
			if err != nil {
				return "", err
			}
			if len(files) != 0 {
				return "", fmt.Errorf("%w: submodule %q is read-only in this work, but files in it changed. Put them back: %s", ErrUnsafe, sub.Path, strings.Join(files, ", "))
			}
			continue
		}
		link, err := m.Commit(ctx, child.Tree, subject)
		if err != nil {
			return "", fmt.Errorf("submodule %q: %w", sub.Path, err)
		}
		if _, err := m.gitIn(ctx, tree, nil, "update-index", "--cacheinfo", "160000", link, sub.Path); err != nil {
			return "", err
		}
	}
	if len(unstaged) != 0 {
		if err := m.onPaths(ctx, tree, unstaged, "add"); err != nil {
			return "", err
		}
	}
	args := []string{"commit", "--quiet", "--no-verify", "-m", subject}
	if _, err := m.resolveIn(ctx, tree, "MERGE_HEAD"); err != nil {
		if _, err := m.gitIn(ctx, tree, nil, "diff", "--cached", "--quiet", "--ignore-submodules=none"); err == nil {
			return m.resolveIn(ctx, tree, "HEAD")
		} else if !exitCode(err, 1) {
			return "", err
		}
		args = append(args, "--no-gpg-sign") // a delivered commit is signed instead
	}
	if err := m.refuseKeys(ctx, tree); err != nil {
		return "", err
	}
	if _, err := m.gitIn(ctx, tree, nil, args...); err != nil {
		return "", err
	}
	return m.resolveIn(ctx, tree, "HEAD")
}

// refuseKeys finds a private key among the staged files. They don't stay
// staged then, so the worker can put it right.
func (m *Manager) refuseKeys(ctx context.Context, tree Worktree) error {
	out, err := m.gitIn(ctx, tree, nil, "diff", "--cached", "--name-only", "--diff-filter=ACMRT", "--no-renames", "-z")
	if err != nil {
		return err
	}
	staged := splitNUL(out)
	for names := range slices.Chunk(staged, 500) {
		found, err := m.gitIn(ctx, tree, nil, append([]string{"grep", "--cached", "-I", "-l", "-z", "-e", "^-----BEGIN .*PRIVATE KEY-----[[:space:]]*$", "--"}, names...)...)
		if err != nil && !exitCode(err, 1) {
			return err
		}
		if len(found) != 0 {
			return errors.Join(fmt.Errorf("%w: these files hold a private key, so nothing was committed: %s", ErrUnsafe, strings.Join(splitNUL(found), ", ")),
				m.onPaths(ctx, tree, staged, "reset", "--quiet"))
		}
	}
	return nil
}

// onPaths runs a Git command in the folder on exactly these paths.
func (m *Manager) onPaths(ctx context.Context, tree Worktree, paths []string, command ...string) error {
	_, err := m.gitIn(ctx, tree, []byte(strings.Join(paths, "\x00")), append(command, "--pathspec-from-file=-", "--pathspec-file-nul")...)
	return err
}

// ownChanges are the changed and new files Git doesn't ignore, besides those
// in submodules. A rename is its old and its new path. Git never enters a
// submodule here: it would use the .git there, which is the agent's. unstaged
// are those the index doesn't have yet: "git add" fails on a deleted file that
// is already out of it, as in a folder with a conflict.
func (m *Manager) ownChanges(ctx context.Context, tree Worktree) (paths, unstaged []string, err error) {
	out, err := m.gitIn(ctx, tree, nil, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return nil, nil, err // the list may be cut off
	}
	for _, entry := range splitNUL(out) {
		paths = append(paths, entry[3:])
		if entry[1] != ' ' {
			unstaged = append(unstaged, entry[3:])
		}
	}
	return paths, unstaged, nil
}

// ownRepository says whether Git listed path as a repository of its own,
// whose files it doesn't list or commit.
func ownRepository(path string) bool { return strings.HasSuffix(path, "/") }

// Diff is what a folder's commit changed since its work began, in its
// submodules too.
func (m *Manager) Diff(ctx context.Context, tree Worktree, commit string) ([]byte, error) {
	return m.gitIn(ctx, tree, nil, "diff", "--no-ext-diff", "--no-color", "--submodule=diff", tree.Base, commit)
}

// ChangedFiles lists the files that differ between two commits of the
// project, those in submodules under the submodule's path. A rename is its
// old and its new path.
func (m *Manager) ChangedFiles(ctx context.Context, p Project, from, to string) ([]string, error) {
	out, err := m.git(ctx, p.Folder, nil, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "--ignore-submodules=none",
		"--no-ext-diff", "--no-textconv", "-r", "-z", from, to, "--")
	if err != nil {
		return nil, err
	}
	paths := splitNUL(out)
	if len(p.Submodules) == 0 {
		return paths, nil
	}
	old, err := m.boundLinks(ctx, p, from)
	if err != nil {
		return nil, err
	}
	next, err := m.boundLinks(ctx, p, to)
	if err != nil {
		return nil, err
	}
	for _, sub := range p.Submodules {
		if old[sub.Path] == next[sub.Path] {
			continue
		}
		files, err := m.ChangedFiles(ctx, sub.Repository, old[sub.Path], next[sub.Path])
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			paths = append(paths, path.Join(sub.Path, file))
		}
	}
	return paths, nil
}
