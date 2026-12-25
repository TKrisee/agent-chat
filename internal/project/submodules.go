package project

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

type submoduleView struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Writable bool   `json:"writable"`
}

func submoduleViews(repo workspace.Project) []submoduleView {
	out := make([]submoduleView, 0, len(repo.Submodules))
	for _, child := range repo.Submodules {
		out = append(out, submoduleView{
			Name: child.Name, Path: child.Path, Writable: child.Repository.TargetRef != "",
		})
	}
	return out
}

func validateSubmodulePart(repo workspace.Project, part partSpec) error {
	if err := validateSubmodulePaths(repo, selectedSubmodules(part)); err != nil {
		return err
	}
	for _, path := range part.Submodules {
		for _, child := range repo.Submodules {
			if child.Path == path && child.Repository.TargetRef == "" {
				return fmt.Errorf("check out a branch in submodule %q before assigning edits", child.Path)
			}
		}
	}
	seen := make(map[string]bool)
	for _, path := range part.SeedFolders {
		if !store.RepoPath(path) || seen[path] {
			return fmt.Errorf("select distinct relative ignored seed folders inside the part repository")
		}
		seen[path] = true
	}
	return nil
}

func validateSubmodulePaths(repo workspace.Project, paths []string) error {
	known := make(map[string]bool, len(repo.Submodules))
	for _, child := range repo.Submodules {
		known[child.Path] = true
	}
	for _, path := range paths {
		if !known[path] {
			return fmt.Errorf("unknown or repeated submodule %q; name an initialized path from the project context", path)
		}
		delete(known, path)
	}
	return nil
}

func selectedSubmodules(part partSpec) []string {
	return append(slices.Clone(part.Submodules), part.ReadSubmodules...)
}

func submoduleReviewContext(delivery workspace.Delivery) string {
	var lines []string
	for _, child := range delivery.Children {
		lines = append(lines, fmt.Sprintf("Submodule %s: pointer %s -> %s. Review its changed files under %s.",
			child.Path, child.Parent, child.Candidate, filepath.Join(delivery.Worktree.Path, child.Path)))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}
