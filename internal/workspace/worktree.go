package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/checkscratch"
	"github.com/TKrisee/slop-machine/internal/platform"
)

// A worker's folder is a `git worktree` of the operator's repository, at a
// commit and on no branch, so it never keeps the operator from using one of
// theirs. Git lists the folders, keeps their commits, and gives them the
// repository's settings and large files.
//
// Only the app runs Git in one. Git's data for it is in the operator's
// repository, which every sandbox an agent's commands run in closes to
// writing (GitData).

// Checkout is one folder to set up: a project at a commit, with the
// submodules the work needs.
type Checkout struct {
	Project    Project
	Commit     string
	Submodules []string
}

// unindexed ends the names of the app's large folders on macOS: Spotlight
// leaves such a folder out. The search of Windows and of Linux desktops leaves
// out the place where the app keeps its data.
var unindexed = map[string]string{"darwin": ".noindex"}[runtime.GOOS]

// workFile marks a set of folders with a worker's work in it, which is
// archived before the folders go. It names the repositories they belong to.
const workFile = ".agentchat-work"

// PrepareFolders sets up folders side by side, laid out as the operator has
// them, so a path such as ../billing from one reaches the other.
func (m *Manager) PrepareFolders(ctx context.Context, folders []Checkout) ([]Worktree, error) {
	paths := make([]string, len(folders))
	for i, folder := range folders {
		if err := m.verifyProject(ctx, folder.Project); err != nil {
			return nil, err
		}
		paths[i] = folder.Project.Folder
	}
	layout, err := CompositeLayout(paths)
	if err != nil {
		return nil, err
	}
	set, err := os.MkdirTemp(m.root, "worktree-*"+unindexed)
	if err != nil {
		return nil, err
	}
	trees := make([]Worktree, len(folders))
	var made []Worktree
	for i, folder := range folders {
		trees[i], err = m.addWorktree(ctx, folder.Project, filepath.Join(set, layout[i]), folder.Commit)
		if err == nil {
			trees[i], err = m.MaterializeSubmodules(ctx, trees[i], folder.Submodules)
		}
		for _, tree := range trees[i].repositories() {
			if tree.GitDir != "" {
				made = append(made, tree)
			}
		}
		if err != nil {
			return nil, errors.Join(err, m.dropSet(context.WithoutCancel(ctx), set, made, ""))
		}
	}
	return trees, nil
}

// PrepareWork is PrepareFolders for a worker, whose work is in the first
// folder. The others come along as its siblings.
func (m *Manager) PrepareWork(ctx context.Context, folders []Checkout) (Worktree, error) {
	trees, err := m.PrepareFolders(ctx, folders)
	if err != nil {
		return Worktree{}, err
	}
	var repositories []string
	for _, folder := range folders {
		for _, repo := range repos(folder.Project) {
			repositories = append(repositories, repo.Repository.CommonDir)
		}
	}
	tree := trees[0]
	tree.Siblings = trees[1:]
	list, err := json.Marshal(repositories)
	if err != nil {
		return tree, err
	}
	return tree, os.WriteFile(filepath.Join(m.set(tree.Path), workFile), list, 0o600)
}

// Finish says the folder's work is combined, so nothing in it needs saving.
func (m *Manager) Finish(tree Worktree) error {
	err := os.Remove(filepath.Join(m.set(tree.Path), workFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Prepare sets up one folder of the project at base, or at the integration
// branch's tip when base is empty.
func (m *Manager) Prepare(ctx context.Context, project Project, base string) (Worktree, error) {
	if base == "" {
		var err error
		if base, err = m.InternalTip(ctx, project); err != nil {
			return Worktree{}, err
		}
	}
	trees, err := m.PrepareFolders(ctx, []Checkout{{Project: project, Commit: base}})
	if err != nil {
		return Worktree{}, err
	}
	return trees[0], nil
}

func (m *Manager) addWorktree(ctx context.Context, project Project, path, commit string) (Worktree, error) {
	tree := Worktree{Path: path, Base: commit, Project: project}
	if !objectID.MatchString(commit) {
		return tree, ErrUnsafe
	}
	if err := m.changeWorktrees(ctx, project.Folder, "add", "--quiet", "--detach", "--no-checkout", path, commit); err != nil {
		return tree, err
	}
	var err error
	if tree.GitDir, err = m.line(ctx, path, "rev-parse", "--absolute-git-dir"); err != nil {
		return tree, err
	}
	if _, err := m.gitIn(ctx, tree, nil, "reset", "--quiet", "--hard"); err != nil {
		return tree, err
	}
	if lfs, err := m.usesLFS(ctx, project.Folder, commit); err != nil {
		return tree, err
	} else if lfs {
		// git-lfs writes each checked-out file in full; its dedup makes them
		// copy-on-write clones of the large-file store. A disk that can't
		// share blocks keeps the full files.
		_, _ = m.gitIn(ctx, tree, nil, "lfs", "dedup")
	}
	return tree, nil
}

// changeWorktrees adds a worktree to Git's list of a repository's, or removes
// one, one at a time: Git fails when it reads the list while another worker's
// folder is just being added.
func (m *Manager) changeWorktrees(ctx context.Context, folder string, command ...string) error {
	m.listing.Lock()
	defer m.listing.Unlock()
	_, err := execGit(ctx, folder, gitRun{env: ownPrograms}, append([]string{"worktree"}, command...)...)
	return err
}

// MaterializeSubmodules sets up the selected submodules in the folder at the
// commits its HEAD records, each a worktree of the submodule's own repository.
func (m *Manager) MaterializeSubmodules(ctx context.Context, parent Worktree, paths []string) (Worktree, error) {
	if len(paths) == 0 {
		return parent, nil
	}
	head, err := m.resolveIn(ctx, parent, "HEAD")
	if err != nil {
		return parent, err
	}
	links, err := m.gitlinks(ctx, parent.Project.Folder, head)
	if err != nil {
		return parent, err
	}
	for _, path := range paths {
		at := slices.IndexFunc(parent.Project.Submodules, func(child Submodule) bool { return child.Path == path })
		if at < 0 || links[path] == "" ||
			slices.ContainsFunc(parent.Submodules, func(child SubmoduleCheckout) bool { return child.Path == path }) {
			return parent, ErrUnsafe
		}
		destination := filepath.Join(parent.Path, path)
		if intact, err := m.intact(destination); err != nil || !intact {
			return parent, submodulePaused(path, "has no checkout placeholder")
		}
		tree, err := m.addWorktree(ctx, parent.Project.Submodules[at].Repository, destination, links[path])
		if err != nil {
			return parent, fmt.Errorf("submodule %q: %w", path, err)
		}
		parent.Submodules = append(slices.Clone(parent.Submodules), SubmoduleCheckout{Path: path, Tree: tree})
	}
	return parent, nil
}

// repositories lists the folder's own checkouts, submodules first.
func (t Worktree) repositories() []Worktree {
	var out []Worktree
	for _, child := range t.Submodules {
		out = append(out, child.Tree)
	}
	return append(out, t)
}

// GitData is where Git keeps its data for the folder, its submodules and its
// siblings: the operator's repositories. Commands may read it, and no agent
// may write there.
func (t Worktree) GitData() []string {
	var folders []string
	for _, repo := range repos(t.Project) {
		folders = append(folders, repo.Repository.CommonDir)
	}
	for _, sibling := range t.Siblings {
		folders = append(folders, sibling.GitData()...)
	}
	return folders
}

// ownPrograms keeps the app's Git in a worker's folder from running a hook
// or file watcher: the operator's settings can name one inside the project,
// which an agent can change.
var ownPrograms = []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null",
	"GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false"}

// gitIn runs Git in the folder with Git's own data for it, whatever its
// .git says.
func (m *Manager) gitIn(ctx context.Context, t Worktree, stdin []byte, args ...string) ([]byte, error) {
	if intact, err := m.intact(t.Path); err != nil {
		return nil, err
	} else if !intact {
		return nil, fmt.Errorf("the working copy's folder %s is gone or was replaced by a link", filepath.Base(t.Path))
	}
	// Only the app runs Git here, so Git may save which files it has compared.
	// Without that every check reads all large files again, and the clean-up
	// after it writes them all anew.
	return execGit(ctx, t.Path, gitRun{stdin: stdin, env: append([]string{"GIT_DIR=" + t.GitDir, "GIT_WORK_TREE=" + t.Path, "GIT_OPTIONAL_LOCKS=1"}, ownPrograms...)}, args...)
}

func (m *Manager) lineIn(ctx context.Context, t Worktree, args ...string) (string, error) {
	out, err := m.gitIn(ctx, t, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

func (m *Manager) resolveIn(ctx context.Context, t Worktree, ref string) (string, error) {
	out, err := m.lineIn(ctx, t, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err == nil && !objectID.MatchString(out) {
		return "", ErrUnsafe
	}
	return out, err
}

// intact reports whether a folder of the app's is still there and its own. A
// command can put a link in the place of a submodule's folder, or of one
// around it, and the app would then change what the link points to.
func (m *Manager) intact(path string) (bool, error) {
	if !within(path, m.root) {
		return false, ErrUnsafe
	}
	rel, err := filepath.Rel(m.root, path)
	if err != nil {
		return false, err
	}
	at := m.root
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		at = filepath.Join(at, name)
		info, err := os.Lstat(at)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().Type() != os.ModeDir {
			return false, nil // a junction on Windows is no plain folder either
		} else if err != nil {
			return false, err
		}
	}
	return true, nil
}

// set is the folder of the app's that holds path and the folders set up
// with it.
func (m *Manager) set(path string) string {
	rel, err := filepath.Rel(m.root, path)
	if err != nil {
		return path
	}
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(m.root, name)
}

// PointGit readies a folder for an agent's turn. The agents' CLIs look at Git
// in it outside any sandbox, and Git runs the programs a repository's
// settings name, so .git in the folder and in each submodule's folder in it
// names Git's own data again, or goes where the folder has none, whatever a
// command made of it. Git also leaves out what goes to the customer as files.
func (m *Manager) PointGit(tree Worktree) error {
	if err := hideFinished(tree.Project.CommonDir); err != nil {
		return err
	}
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	data := map[string]string{".": tree.GitDir}
	for _, sub := range tree.Project.Submodules {
		data[sub.Path] = ""
	}
	for _, child := range tree.Submodules {
		data[child.Path] = child.Tree.GitDir
	}
	for folder, gitDir := range data {
		if intact, err := m.intact(filepath.Join(tree.Path, folder)); err != nil {
			return err
		} else if !intact {
			continue
		}
		pointer := filepath.Join(folder, ".git")
		if err := checkscratch.RemoveIn(root, pointer); err != nil {
			return err
		}
		if gitDir == "" {
			continue
		}
		if err := root.WriteFile(pointer, []byte("gitdir: "+filepath.ToSlash(gitDir)+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// CompositeLayout maps member folders to relative paths under their deepest
// common parent. Without a common parent below the filesystem root, the full
// path is mirrored. Nested or repeated folders are refused.
func CompositeLayout(folders []string) ([]string, error) {
	if len(folders) == 0 {
		return nil, ErrUnsafe
	}
	for i, folder := range folders {
		if !filepath.IsAbs(folder) || filepath.Clean(folder) != folder {
			return nil, ErrUnsafe
		}
		for _, other := range folders[:i] {
			if folder == other || within(folder, other) || within(other, folder) {
				return nil, fmt.Errorf("%w: %s and %s overlap", ErrUnsafe, other, folder)
			}
		}
	}
	parent := filepath.Dir(folders[0])
	for _, folder := range folders[1:] {
		for !within(folder, parent) {
			next := filepath.Dir(parent)
			if next == parent {
				break
			}
			parent = next
		}
	}
	layout := make([]string, len(folders))
	for i, folder := range folders {
		rel, err := filepath.Rel(parent, folder)
		if err != nil || !within(folder, parent) {
			return nil, ErrUnsafe
		}
		if parent == filepath.Dir(parent) {
			rel = strings.TrimPrefix(folder, string(filepath.Separator))
		}
		layout[i] = rel
	}
	return layout, nil
}

func within(path, parent string) bool {
	return path != parent && platform.Inside(parent, path)
}
