package workspace

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

// Submodule identifies an immediate local child repository. Gitlink is the
// attachment pin. Later attempts use the gitlink from their frozen parent tip.
type Submodule struct {
	Path, Name string
	Repository Project
	Gitlink    string
}

type SubmoduleCheckout struct {
	Path     string
	Tree     Worktree
	ReadOnly bool `json:",omitempty"`
}

// repos lists the project's attached submodules, then the project itself
// (Path ""), each with the commit it was attached at: one loop for a Git
// command that runs in every repository, submodules first since the project
// records their commits.
func repos(p Project) []Submodule {
	return append(slices.Clone(p.Submodules), Submodule{Repository: p, Gitlink: p.InitialTip})
}

func (p Project) Equal(other Project) bool {
	return reflect.DeepEqual(p, other)
}

func submodulePaused(path, reason string) error {
	return fmt.Errorf("%w: submodule %q %s", ErrPending, path, reason)
}

func (m *Manager) submoduleNames(ctx context.Context, parent Project, commit string) (map[string]string, error) {
	out, err := m.git(ctx, parent.Folder, nil, "config", "--no-includes", "--null", "--blob", commit+":.gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		return nil, fmt.Errorf("%w: committed .gitmodules does not map the submodules", ErrPending)
	}
	names := map[string]string{}
	for _, entry := range splitNUL(out) {
		key, path, _ := strings.Cut(entry, "\n")
		names[path] = strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
	}
	return names, nil
}

// inspectSubmodules lists the parent's initialized submodules at commit.
func (m *Manager) inspectSubmodules(ctx context.Context, parent Project, commit string) ([]Submodule, error) {
	links, err := m.gitlinks(ctx, parent.Folder, commit)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	names, err := m.submoduleNames(ctx, parent, commit)
	if err != nil {
		return nil, err
	}
	var out []Submodule
	for _, path := range slices.Sorted(maps.Keys(links)) {
		name, pin := names[path], links[path]
		if name == "" {
			return nil, submodulePaused(path, "has no committed definition in .gitmodules")
		}
		folder := filepath.Join(parent.Folder, path)
		common, err := m.repoIdentity(ctx, folder)
		if err != nil {
			return nil, submodulePaused(path, "is not initialized. Run git submodule update --init before resuming")
		}
		child := Submodule{Path: path, Name: name, Repository: Project{Folder: folder, CommonDir: common, InitialTip: pin}, Gitlink: pin}
		branch, err := m.line(ctx, folder, "symbolic-ref", "--quiet", "HEAD")
		if err != nil && !exitCode(err, 1) {
			return nil, err
		}
		child.Repository.TargetRef = branch
		if err := m.submoduleSafe(ctx, child, pin); err != nil {
			return nil, err
		}
		out = append(out, child)
	}
	return out, nil
}

// verifySubmoduleIdentity asks Git whether the child folder is still the
// attached submodule's repository.
func (m *Manager) verifySubmoduleIdentity(ctx context.Context, parent Project, child Submodule) error {
	common, err := m.repoIdentity(ctx, child.Repository.Folder)
	if err != nil || common != child.Repository.CommonDir {
		return submodulePaused(child.Path, "is no longer the attached submodule repository")
	}
	return nil
}

func (m *Manager) submoduleSafe(ctx context.Context, child Submodule, pin string) error {
	nested, err := m.gitlinks(ctx, child.Repository.Folder, pin)
	if err != nil {
		return submodulePaused(child.Path, "does not have the recorded commit locally")
	}
	if len(nested) != 0 {
		return submodulePaused(child.Path, "contains a nested submodule")
	}
	return nil
}

func (m *Manager) verifyAttachedSubmodules(ctx context.Context, parent Project) error {
	links, err := m.gitlinks(ctx, parent.Folder, "HEAD")
	if err != nil {
		return err
	}
	if len(links) != len(parent.Submodules) {
		return fmt.Errorf("%w: the tracked submodule inventory changed", ErrPending)
	}
	for _, child := range parent.Submodules {
		if links[child.Path] == "" {
			return submodulePaused(child.Path, "was moved or removed")
		}
		if err := m.verifySubmoduleIdentity(ctx, parent, child); err != nil {
			return err
		}
	}
	return nil
}
