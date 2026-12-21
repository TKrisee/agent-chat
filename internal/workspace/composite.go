package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ownedPath accepts a plain app worktree directly under the manager root, or
// a member checkout inside an app-owned composite-* directory there.
func (m *Manager) ownedPath(tree Worktree) bool {
	if tree.Composite == "" {
		return filepath.Dir(tree.Path) == m.root && strings.HasPrefix(filepath.Base(tree.Path), "worktree-")
	}
	if filepath.Dir(tree.Composite) != m.root || !strings.HasPrefix(filepath.Base(tree.Composite), "composite-") {
		return false
	}
	rel, err := filepath.Rel(tree.Composite, tree.Path)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}

// CompositeMember is one repository in a multi-folder checkout.
type CompositeMember struct {
	Project Project
	// Base is the commit to check out: the part's base for the writable
	// member, the current integration tip for read-only siblings.
	Base string
}

// Composite is one attempt's directory mirroring the members' relative
// layout, so path dependencies such as ../billing keep resolving.
type Composite struct {
	Root     string
	Identity string
	Members  []Worktree
	// Layout holds each member's path relative to Root, in member order.
	Layout []string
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
	if len(folders) == 1 {
		parent = filepath.Dir(folders[0])
	}
	layout := make([]string, len(folders))
	for i, folder := range folders {
		rel, err := filepath.Rel(parent, folder)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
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
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// PrepareComposite creates detached checkouts of every member in one
// composite directory. record runs once the directory exists and before any
// checkout is added, so a crash leaves a journaled, removable directory.
func (m *Manager) PrepareComposite(ctx context.Context, members []CompositeMember, record func(Composite) error) (result Composite, runErr error) {
	folders := make([]string, len(members))
	for i, member := range members {
		if err := m.verifyProject(ctx, member.Project); err != nil {
			return Composite{}, err
		}
		if !objectID.MatchString(member.Base) {
			return Composite{}, ErrUnsafe
		}
		if err := m.checkAttributes(ctx, member.Project.Folder, member.Base); err != nil {
			return Composite{}, err
		}
		folders[i] = member.Project.Folder
	}
	layout, err := CompositeLayout(folders)
	if err != nil {
		return Composite{}, err
	}
	root, err := os.MkdirTemp(m.root, "composite-")
	if err != nil {
		return Composite{}, err
	}
	identity, err := directoryIdentity(root)
	if err != nil {
		return Composite{}, errors.Join(err, removeEmpty(root))
	}
	composite := Composite{Root: root, Identity: identity, Layout: layout}
	for i, member := range members {
		path := filepath.Join(root, layout[i])
		composite.Members = append(composite.Members, Worktree{Path: path, Base: member.Base, Project: member.Project, Composite: root})
	}
	for i := range composite.Members {
		tree := &composite.Members[i]
		if err := os.MkdirAll(tree.Path, 0700); err != nil {
			return Composite{}, errors.Join(err, os.RemoveAll(root))
		}
		id, err := directoryIdentity(tree.Path)
		if err != nil {
			return Composite{}, errors.Join(err, os.RemoveAll(root))
		}
		tree.Identity = id
	}
	if record != nil {
		if err := record(composite); err != nil {
			return Composite{}, errors.Join(err, os.RemoveAll(root))
		}
	}
	defer func() {
		if runErr != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			runErr = errors.Join(runErr, m.RemoveComposite(cleanup, composite))
		}
	}()
	for i := range composite.Members {
		tree := &composite.Members[i]
		if _, err := m.line(ctx, tree.Project.Folder, "worktree", "add", "--detach", tree.Path, tree.Base); err != nil {
			return composite, err
		}
	}
	return composite, nil
}

// RemoveComposite removes every clean member checkout, then the empty
// layout directories and the composite root. A dirty member is left in
// place with the rest of its layout, and the error says so.
func (m *Manager) RemoveComposite(ctx context.Context, composite Composite) error {
	if filepath.Dir(composite.Root) != m.root || !strings.HasPrefix(filepath.Base(composite.Root), "composite-") {
		return ErrUnsafe
	}
	identity, err := directoryIdentity(composite.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || identity != composite.Identity || len(composite.Members) != len(composite.Layout) {
		return ErrUnsafe
	}
	var failure error
	for i, tree := range composite.Members {
		if tree.Composite != composite.Root || !m.ownedPath(tree) || tree.Path != filepath.Join(composite.Root, composite.Layout[i]) {
			return ErrUnsafe
		}
		id, err := directoryIdentity(tree.Path)
		if errors.Is(err, os.ErrNotExist) {
			failure = errors.Join(failure, m.removeMissingWorktree(ctx, tree))
			continue
		}
		real, canonicalErr := filepath.EvalSymlinks(tree.Path)
		if err != nil || canonicalErr != nil || real != tree.Path || id != tree.Identity {
			return ErrUnsafe
		}
		if _, err := os.Lstat(filepath.Join(tree.Path, ".git")); errors.Is(err, os.ErrNotExist) {
			failure = errors.Join(failure, removeEmpty(tree.Path), m.removeMissingWorktree(ctx, tree))
			continue
		}
		if tree.SettledCheck {
			err = m.RemoveSettledCheck(ctx, tree)
		} else if tree.SettledHead != "" {
			err = m.RemoveSettled(ctx, tree)
		} else {
			err = m.Remove(ctx, tree)
		}
		failure = errors.Join(failure, err)
	}
	if failure != nil {
		return failure
	}
	// Remove the now-empty layout directories, deepest first.
	var dirs []string
	for _, rel := range composite.Layout {
		for dir := filepath.Join(composite.Root, rel); dir != composite.Root && within(dir, composite.Root); dir = filepath.Dir(dir) {
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	slices.SortFunc(dirs, func(a, b string) int {
		return strings.Count(b, string(filepath.Separator)) - strings.Count(a, string(filepath.Separator))
	})
	for _, dir := range dirs {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(composite.Root)
}

func removeEmpty(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// OutsideLinks lists tracked symlinks whose targets resolve outside every
// member checkout, such as a path dependency on a folder that is not a
// project member. Absolute link targets are listed too.
func (m *Manager) OutsideLinks(ctx context.Context, composite Composite) ([]string, error) {
	identity, err := directoryIdentity(composite.Root)
	if err != nil || identity != composite.Identity || len(composite.Members) != len(composite.Layout) {
		return nil, ErrUnsafe
	}
	for i, tree := range composite.Members {
		if tree.Composite != composite.Root || !m.ownedPath(tree) || tree.Path != filepath.Join(composite.Root, composite.Layout[i]) {
			return nil, ErrUnsafe
		}
		if err := m.verifyWorktree(ctx, tree); err != nil {
			return nil, err
		}
	}
	var outside []string
	for i, tree := range composite.Members {
		out, err := m.git(ctx, tree.Path, nil, "ls-files", "-s", "-z")
		if err != nil {
			return nil, err
		}
		for _, entry := range splitNUL(out) {
			meta, path, ok := strings.Cut(entry, "\t")
			if !ok || !strings.HasPrefix(meta, "120000 ") {
				continue
			}
			link := filepath.Join(tree.Path, path)
			target, err := os.Readlink(link)
			if err != nil {
				return nil, err
			}
			resolved, resolveErr := filepath.EvalSymlinks(link)
			inMember := slices.ContainsFunc(composite.Members, func(member Worktree) bool {
				return resolved == member.Path || within(resolved, member.Path)
			})
			if filepath.IsAbs(target) || resolveErr != nil || !inMember {
				outside = append(outside, filepath.Join(composite.Layout[i], path)+" -> "+target)
			}
		}
	}
	return outside, nil
}
