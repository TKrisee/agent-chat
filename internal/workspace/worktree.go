package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (m *Manager) Prepare(ctx context.Context, project Project, base string) (Worktree, error) {
	return m.PrepareRecorded(ctx, project, base, nil)
}

// PrepareRecorded records ownership before creating the Git checkout.
func (m *Manager) PrepareRecorded(ctx context.Context, project Project, base string, record func(Worktree) error) (Worktree, error) {

	if err := m.verifyProject(ctx, project); err != nil {
		return Worktree{}, err
	}
	if base == "" {
		var err error
		base, err = m.resolve(ctx, project.Folder, InternalRef)
		if err != nil {
			return Worktree{}, err
		}
	}
	if !objectID.MatchString(base) {
		return Worktree{}, ErrUnsafe
	}
	if err := m.checkAttributes(ctx, project.Folder, base); err != nil {
		return Worktree{}, err
	}
	path, err := os.MkdirTemp(m.root, "worktree-")
	if err != nil {
		return Worktree{}, err
	}
	id, err := directoryIdentity(path)
	if err != nil {
		return Worktree{}, err
	}
	tree := Worktree{Path: path, Base: base, Project: project, Identity: id}
	if record != nil {
		if err := record(tree); err != nil {
			_ = os.Remove(path)
			return Worktree{}, err
		}
	}
	if _, err := m.line(ctx, project.Folder, "worktree", "add", "--detach", path, base); err != nil {
		_ = os.Remove(path)
		return Worktree{}, err
	}
	return Worktree{Path: path, Base: base, Project: project, Identity: id}, nil
}

func directoryIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok {
		return "", ErrUnsafe
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}

func (m *Manager) verifyWorktree(ctx context.Context, tree Worktree) error {
	if tree.Identity == "" || !objectID.MatchString(tree.Base) || !m.ownedPath(tree) {
		return ErrUnsafe
	}
	actual, err := canonicalDir(tree.Path)
	if err != nil {
		return err
	}
	if actual != tree.Path || actual == tree.Project.Folder {
		return ErrUnsafe
	}
	id, err := directoryIdentity(tree.Path)
	if err != nil {
		return err
	}
	if id != tree.Identity {
		return fmt.Errorf("%w: scratch directory ownership changed", ErrUnsafe)
	}
	common, err := m.repoIdentity(ctx, tree.Path)
	if err != nil {
		return err
	}
	if tree.Project.CommonDir != common {
		return ErrUnsafe
	}
	branch, err := m.line(ctx, tree.Path, "symbolic-ref", "--quiet", "HEAD")
	if err == nil || !exitCode(err, 1) {
		return fmt.Errorf("%w: scratch HEAD must be detached, found %q", ErrUnsafe, branch)
	}
	return nil
}

// Capture commits only explicitly listed paths in an owned detached worktree.
func (m *Manager) Capture(ctx context.Context, tree Worktree, paths []string, subject string) (string, error) {
	return m.capture(ctx, tree, paths, subject, "")
}

func (m *Manager) CaptureCheckedTree(ctx context.Context, tree Worktree, paths []string, subject, expectedTree string) (string, error) {
	if !objectID.MatchString(expectedTree) {
		return "", ErrUnsafe
	}
	return m.capture(ctx, tree, paths, subject, expectedTree)
}

func (m *Manager) capture(ctx context.Context, tree Worktree, paths []string, subject, expectedTree string) (string, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return "", err
	}
	head, err := m.resolve(ctx, tree.Path, "HEAD")
	if err != nil {
		return "", err
	}
	if head != tree.Base {
		return "", ErrStale
	}
	if len(paths) == 0 || strings.TrimSpace(subject) == "" {
		return "", ErrUnsafe
	}
	out, err := m.git(ctx, tree.Path, nil, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", err
	}
	if len(out) != 0 {
		return "", fmt.Errorf("%w: scratch index already contains staged changes", ErrUnsafe)
	}
	if err := m.stage(ctx, tree, paths); err != nil {
		return "", m.restoreScratchIndex(ctx, tree, err)
	}
	if expectedTree != "" {
		actual, err := m.line(ctx, tree.Path, "write-tree")
		if err != nil {
			return "", m.restoreScratchIndex(ctx, tree, err)
		}
		if actual != expectedTree {
			return "", m.restoreScratchIndex(ctx, tree, ErrStale)
		}
	}
	commit, err := m.commit(ctx, tree, subject)
	if err != nil {
		return "", m.restoreScratchIndex(ctx, tree, err)
	}
	return commit, nil
}

func (m *Manager) restoreScratchIndex(ctx context.Context, tree Worktree, captureErr error) error {
	// Capture required an unchanged index. Restore that exact index without
	// touching files so the worker can correct a rejected staged candidate.
	_, restoreErr := m.line(ctx, tree.Path, "read-tree", "HEAD")
	return errors.Join(captureErr, restoreErr)
}

func (m *Manager) stage(ctx context.Context, tree Worktree, paths []string) error {
	return m.stageAtIndex(ctx, tree, paths, "")
}

func (m *Manager) stageAtIndex(ctx context.Context, tree Worktree, paths []string, index string) error {
	if err := m.rejectWarmCapture(tree, paths); err != nil {
		return err
	}
	for _, path := range paths {
		clean := filepath.Clean(path)
		if path == "" || filepath.IsAbs(path) || clean != path || clean == "." || clean == ".." ||
			strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.ContainsRune(clean, 0) {
			return fmt.Errorf("%w: path must be a clean worktree-relative path", ErrUnsafe)
		}
		for _, segment := range strings.Split(clean, string(filepath.Separator)) {
			if strings.EqualFold(segment, ".git") {
				return ErrUnsafe
			}
		}
		if appScratchPath(clean) {
			return fmt.Errorf("%w: app scratch cannot be staged", ErrUnsafe)
		}
	}
	if err := m.checkAttributes(ctx, tree.Path, ""); err != nil {
		return err
	}
	args := append([]string{"add", "--"}, paths...)
	_, err := m.gitAtIndex(ctx, tree.Path, index, nil, args...)
	return err
}

func (m *Manager) commit(ctx context.Context, tree Worktree, subject string) (string, error) {
	if strings.TrimSpace(subject) == "" {
		return "", ErrUnsafe
	}
	all, err := m.git(ctx, tree.Path, nil, "diff", "--cached", "--name-only", "--no-renames", "-z")
	if err != nil {
		return "", err
	}
	for _, path := range splitNUL(all) {
		if appScratchPath(path) {
			return "", fmt.Errorf("%w: app scratch cannot be committed", ErrUnsafe)
		}
	}
	paths, err := m.git(ctx, tree.Path, nil, "diff", "--cached", "--name-only", "--diff-filter=ACMRT", "--no-renames", "-z")
	if err != nil {
		return "", err
	}
	changed := splitNUL(paths)
	for _, path := range changed {
		name := strings.ToLower(filepath.Base(path))
		if strings.HasPrefix(name, ".env") || strings.HasPrefix(name, "id_") || strings.HasSuffix(name, ".pem") {
			return "", fmt.Errorf("%w: credential-like path %q", ErrUnsafe, path)
		}
	}
	if len(changed) != 0 {
		args := append([]string{"grep", "--cached", "-I", "-l", "-z", "-e", "^-----BEGIN .*PRIVATE KEY-----[[:space:]]*$", "--"}, changed...)
		out, err := m.git(ctx, tree.Path, nil, args...)
		if err != nil && !exitCode(err, 1) {
			return "", err
		}
		if len(out) != 0 {
			return "", fmt.Errorf("%w: private key header in a staged file", ErrUnsafe)
		}
	}
	if _, err := m.line(ctx, tree.Path, "commit", "-m", subject); err != nil {
		return "", err
	}
	return m.resolve(ctx, tree.Path, "HEAD")
}

// Remove only succeeds for a registered, clean scratch tree. The caller must
// settle the attempt and reap children first. Unfinished edits remain in place.
func (m *Manager) Remove(ctx context.Context, tree Worktree) error {
	return m.remove(ctx, tree, false)
}

// RemoveSettledCheck can reap untracked output produced by a
// successful check in its own detached worktree. Author worktrees use Remove.
func (m *Manager) RemoveSettledCheck(ctx context.Context, tree Worktree) error {
	if tree.Identity == "" || tree.SettledHead != tree.Base || !objectID.MatchString(tree.SettledHead) {
		return fmt.Errorf("%w: no verified ownership and HEAD for settled scratch", ErrPending)
	}
	return m.remove(ctx, tree, true)
}

func (m *Manager) remove(ctx context.Context, tree Worktree, checkOutput bool) error {
	if !objectID.MatchString(tree.Base) || !m.ownedPath(tree) {
		return ErrUnsafe
	}
	if err := m.verifyWorktree(ctx, tree); err != nil {
		if _, missing := os.Lstat(tree.Path); errors.Is(missing, os.ErrNotExist) {
			return m.removeMissingWorktree(ctx, tree)
		}
		return err
	}
	if tree.SettledHead != "" {
		current, err := m.resolve(ctx, tree.Path, "HEAD")
		if err != nil {
			return err
		}
		if current != tree.SettledHead {
			return fmt.Errorf("%w: settled scratch HEAD changed", ErrStale)
		}
	}
	if err := m.checkAttributes(ctx, tree.Path, ""); err != nil {
		return err
	}
	if tree.SettledHead != "" {
		if err := m.clearWarmInputs(ctx, tree); err != nil {
			return err
		}
	}
	status, err := m.settlementStatus(ctx, tree)
	if err != nil {
		return err
	}
	dirty := fmt.Errorf("%w: dirty scratch worktree has not been settled", ErrPending)
	if checkOutput {
		if err := m.removeCheckOutput(ctx, tree, status, nil); err != nil {
			return errors.Join(dirty, err)
		}
	} else if len(status) != 0 {
		if tree.SettledHead == "" {
			return dirty
		}
		root, err := os.OpenRoot(tree.Path)
		if err != nil {
			return errors.Join(dirty, err)
		}
		defer root.Close()
		info, err := root.Stat(".")
		if err != nil {
			return errors.Join(dirty, err)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || fmt.Sprintf("%d:%d", st.Dev, st.Ino) != tree.Identity {
			return errors.Join(dirty, ErrStale)
		}
		dirs, eligible, err := emptyIgnoredDirs(root, status)
		if err != nil || !eligible {
			return errors.Join(dirty, err)
		}
		for _, dir := range dirs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := removeEmptyIgnoredDir(root, dir); err != nil {
				return errors.Join(dirty, err)
			}
		}
		status, err = m.settlementStatus(ctx, tree)
		if err != nil || len(status) != 0 {
			return errors.Join(dirty, err)
		}
	}
	_, err = m.line(ctx, tree.Project.Folder, "worktree", "remove", tree.Path)
	return err
}

func (m *Manager) settlementStatus(ctx context.Context, tree Worktree) ([]byte, error) {
	return m.git(ctx, tree.Path, nil, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching", "-z")
}

// Inspect every output before removing any. Rooted operations cannot follow a
// path outside the checked-out directory. Links are unlinked as leaves.
// Devices, special files, and mount crossings are ineligible.
func (m *Manager) removeCheckOutput(ctx context.Context, tree Worktree, status []byte, ignoredDirs map[string]bool) error {
	tracked, err := m.git(ctx, tree.Path, nil, "ls-files", "--cached", "-z")
	if err != nil {
		return err
	}
	protected := map[string]bool{}
	for _, path := range splitNUL(tracked) {
		for path != "." && !protected[path] {
			protected[path] = true
			path = filepath.Dir(path)
		}
	}
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	identity, ok := info.Sys().(*syscall.Stat_t)
	if !ok || fmt.Sprintf("%d:%d", identity.Dev, identity.Ino) != tree.Identity {
		return ErrUnsafe
	}
	// Git status omits special files such as FIFOs, even with -uall.
	// Inspect the whole checkout before letting Git remove the worktree.
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Dev != identity.Dev || entry.IsDir() != info.IsDir() ||
			!(info.IsDir() || info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return ErrUnsafe
		}
		if info.IsDir() && ignoredDirs[path] {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	type output struct {
		path string
		info os.FileInfo
	}
	var outputs []output
	seen := map[string]bool{}
	var inspect func(string) error
	inspect = func(path string) error {
		if seen[path] {
			return nil
		}
		if !filepath.IsLocal(path) || path == "." || protected[path] {
			return ErrUnsafe
		}
		for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
			info, err := root.Lstat(parent)
			if err != nil {
				return err
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok || !info.IsDir() || st.Dev != identity.Dev {
				return ErrUnsafe
			}
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Dev != identity.Dev ||
			!(info.IsDir() || info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return ErrUnsafe
		}
		seen[path] = true
		if info.IsDir() {
			dir, err := root.Open(path)
			if err != nil {
				return err
			}
			opened, statErr := dir.Stat()
			if statErr != nil || !os.SameFile(info, opened) {
				_ = dir.Close()
				return ErrUnsafe
			}
			entries, err := dir.ReadDir(-1)
			_ = dir.Close()
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := inspect(filepath.Join(path, entry.Name())); err != nil {
					return err
				}
			}
		}
		outputs = append(outputs, output{path, info})
		return nil
	}
	for _, entry := range splitNUL(status) {
		if !strings.HasPrefix(entry, "?? ") && !strings.HasPrefix(entry, "!! ") {
			return ErrUnsafe
		}
		if err := inspect(strings.TrimSuffix(entry[3:], "/")); err != nil {
			return err
		}
	}
	for _, item := range outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := root.Lstat(item.path)
		if err != nil {
			return err
		}
		if !os.SameFile(item.info, current) || item.info.Mode().Type() != current.Mode().Type() {
			return ErrUnsafe
		}
		if err := root.Remove(item.path); err != nil {
			return err
		}
	}
	return nil
}

// RemoveSettled replays a recorded cleanup only when the caller supplied the
// original directory identity and the exact HEAD from the settled outcome.
func (m *Manager) RemoveSettled(ctx context.Context, tree Worktree) error {
	if tree.Identity == "" || !objectID.MatchString(tree.SettledHead) {
		return fmt.Errorf("%w: no verified ownership and HEAD for settled scratch", ErrPending)
	}
	return m.Remove(ctx, tree)
}

func (m *Manager) removeMissingWorktree(ctx context.Context, tree Worktree) error {
	if err := m.verifyProject(ctx, tree.Project); err != nil {
		return err
	}
	out, err := m.git(ctx, tree.Project.Folder, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	fields := strings.Split(string(out), "\x00")
	for i, field := range fields {
		if field != "worktree "+tree.Path {
			continue
		}
		var head string
		var detached, locked bool
		for _, value := range fields[i+1:] {
			if value == "" {
				break
			}
			switch {
			case strings.HasPrefix(value, "HEAD "):
				head = strings.TrimPrefix(value, "HEAD ")
			case value == "detached":
				detached = true
			case value == "locked" || strings.HasPrefix(value, "locked "):
				locked = true
			}
		}
		if tree.Identity == "" || !objectID.MatchString(tree.SettledHead) || head != tree.SettledHead || !detached || locked {
			return fmt.Errorf("%w: missing scratch has no matching settled registration", ErrPending)
		}
		// Target one recorded entry. Never prune neighboring worktrees or force
		// removal when Git detects a lock or changing checkout.
		_, err = m.line(ctx, tree.Project.Folder, "worktree", "remove", tree.Path)
		return err
	}
	return nil
}

// checkAttributes fails closed on executable Git filters and custom merge
// drivers. It inspects Git attributes without running a checkout or a driver.
func (m *Manager) checkAttributes(ctx context.Context, folder, treeish string) error {
	var paths []byte
	var err error
	args := []string{"check-attr", "-z", "--stdin"}
	if treeish == "" {
		paths, err = m.git(ctx, folder, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	} else {
		paths, err = m.git(ctx, folder, nil, "ls-tree", "-r", "--name-only", "-z", treeish)
		args = append(args, "--source", treeish)
	}
	if err != nil || len(paths) == 0 {
		return err
	}
	args = append(args, "filter", "merge")
	out, err := m.git(ctx, folder, paths, args...)
	if err != nil {
		return err
	}
	fields := splitNUL(out)
	if len(fields)%3 != 0 {
		return ErrUnsafe
	}
	for i := 0; i < len(fields); i += 3 {
		path, attr, value := fields[i], fields[i+1], fields[i+2]
		if value == "unspecified" || value == "unset" || value == "set" {
			continue
		}
		if attr == "merge" && (value == "text" || value == "binary" || value == "union") {
			continue
		}
		return fmt.Errorf("%w: %s attribute %q on %q requires a verified local handler", ErrPending, attr, value, path)
	}
	return nil
}

func (m *Manager) clean(ctx context.Context, folder string) (bool, error) {
	out, err := m.git(ctx, folder, nil, "status", "--porcelain=v1", "--untracked-files=all", "-z")
	return len(out) == 0, err
}

// ChangedPaths returns tracked changes and unignored new files in an owned
// worktree. Rename pairs are returned as separate delete/add paths.
func (m *Manager) ChangedPaths(ctx context.Context, tree Worktree) ([]string, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return nil, err
	}
	if err := m.checkAttributes(ctx, tree.Path, ""); err != nil {
		return nil, err
	}
	tracked, err := m.git(ctx, tree.Path, nil, "diff", "--name-only", "--no-renames", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	untracked, err := m.git(ctx, tree.Path, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	result := []string{}
	links, err := m.visibleWarmLinks(ctx, tree)
	if err != nil {
		return nil, err
	}
	visible := splitNUL(tracked)
	for _, path := range splitNUL(untracked) {
		if !links[path] {
			visible = append(visible, path)
		}
	}
	for _, path := range visible {
		if !paths[path] && !appScratchPath(path) {
			result = append(result, path)
			paths[path] = true
		}
	}
	if err := m.rejectWarmCapture(tree, result); err != nil {
		return nil, err
	}
	return result, nil
}

func appScratchPath(path string) bool {
	for _, segment := range strings.Split(path, string(filepath.Separator)) {
		if strings.HasPrefix(segment, ".agentchat-worker-") ||
			strings.HasPrefix(segment, ".agentchat-prepare-") ||
			strings.HasPrefix(segment, ".agentchat-check-") ||
			strings.HasPrefix(segment, ".agentchat-lock-") {
			return true
		}
	}
	return false
}

// HasRuntimeScratch detects leftover transient state in the root of an owned
// attempt. A caller must quarantine the attempt rather than reuse or reap it.
func (m *Manager) HasRuntimeScratch(ctx context.Context, tree Worktree) (bool, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return false, err
	}
	items, err := os.ReadDir(tree.Path)
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if appScratchPath(item.Name()) {
			return true, nil
		}
	}
	return false, nil
}

// WorktreeHead returns the HEAD of an existing verified detached attempt.
func (m *Manager) WorktreeHead(ctx context.Context, tree Worktree) (string, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return "", err
	}
	return m.resolve(ctx, tree.Path, "HEAD")
}

// VerifyRetained proves a recorded candidate is still the exact clean,
// single-commit result of this attempt and based on the verified integration
// history. It neither mutates the attempt nor runs its files.
func (m *Manager) VerifyRetained(ctx context.Context, tree Worktree, commit, expectedTip string) error {
	if !objectID.MatchString(commit) || !objectID.MatchString(expectedTip) {
		return ErrUnsafe
	}
	head, err := m.WorktreeHead(ctx, tree)
	if err != nil {
		return err
	}
	if head != commit {
		return ErrStale
	}
	tip, err := m.InternalTip(ctx, tree.Project)
	if err != nil {
		return err
	}
	if tip != expectedTip {
		return ErrStale
	}
	if err := m.singleParent(ctx, tree.Path, commit, tree.Base); err != nil {
		return err
	}
	if _, err := m.line(ctx, tree.Path, "merge-base", "--is-ancestor", tree.Base, tip); err != nil {
		return ErrStale
	}
	if err := m.checkAttributes(ctx, tree.Path, ""); err != nil {
		return err
	}
	status, err := m.git(ctx, tree.Path, nil, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching", "-z")
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("%w: retained worktree has changed since capture", ErrStale)
	}
	return nil
}
