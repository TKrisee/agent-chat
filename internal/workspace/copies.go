package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/checkscratch"
)

// CleanCopies removes the app's folders of the projects and their
// submodules, except those live names and the ones set up beside them. A
// worker's unsaved work goes on an archive ref first. Git lists the
// folders, also ones that are gone already.
func (m *Manager) CleanCopies(ctx context.Context, projects []Project, projectID string, live []string) error {
	kept := map[string]bool{}
	for _, path := range live {
		kept[m.set(path)] = true
	}
	var failure error
	sets := map[string][]Worktree{}
	for _, p := range projects {
		for _, repo := range repos(p) {
			trees, err := m.worktrees(repo.Repository.CommonDir)
			failure = errors.Join(failure, err)
			for _, tree := range trees {
				sets[m.set(tree.Path)] = append(sets[m.set(tree.Path)], tree)
			}
		}
	}
	for set, trees := range sets {
		if !kept[set] {
			failure = errors.Join(failure, m.dropSet(ctx, set, trees, projectID))
		}
	}
	return failure
}

// CleanLeftovers removes everything else in the app's folder of worktrees
// besides the projects' package caches: folders of projects that are gone,
// whose unsaved work is archived too, and what a stopped run left. Call it
// when no work runs.
func (m *Manager) CleanLeftovers(ctx context.Context, projectIDs, live []string) error {
	kept := map[string]bool{}
	for _, path := range live {
		kept[m.set(path)] = true
	}
	for _, id := range projectIDs {
		cache, err := m.CacheFolder(id)
		if err != nil {
			return err
		}
		kept[cache] = true
	}
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return err
	}
	var failure error
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if set := filepath.Join(m.root, entry.Name()); !kept[set] {
			failure = errors.Join(failure, m.dropLeftover(ctx, set))
		}
	}
	return failure
}

func (m *Manager) dropLeftover(ctx context.Context, set string) error {
	list, err := os.ReadFile(filepath.Join(set, workFile))
	if err != nil { // no worker's work is in it
		return checkscratch.RemoveAll(set)
	}
	var repositories []string
	if err := json.Unmarshal(list, &repositories); err != nil {
		return err
	}
	var trees []Worktree
	for _, dir := range repositories {
		all, err := m.worktrees(dir)
		if err != nil {
			return err
		}
		for _, tree := range all {
			if m.set(tree.Path) == set {
				trees = append(trees, tree)
			}
		}
	}
	return m.dropSet(ctx, set, trees, "removed-project")
}

// worktrees reads Git's list of a repository's worktrees and returns those
// in the app's folder, never one of the operator's own.
func (m *Manager) worktrees(commonDir string) ([]Worktree, error) {
	if _, err := os.Stat(commonDir); err != nil {
		return nil, err // such as a drive that isn't plugged in
	}
	list := filepath.Join(commonDir, "worktrees")
	entries, err := os.ReadDir(list)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var trees []Worktree
	for _, entry := range entries {
		tree := Worktree{GitDir: filepath.Join(list, entry.Name()), Project: Project{Folder: commonDir}}
		pointer, err := os.ReadFile(filepath.Join(tree.GitDir, "gitdir"))
		if err != nil {
			continue // not a worktree yet, or not one any more
		}
		tree.Path = filepath.Dir(strings.TrimSpace(string(pointer)))
		if !filepath.IsAbs(tree.Path) {
			tree.Path = filepath.Join(tree.GitDir, tree.Path)
		}
		if within(tree.Path, m.root) {
			trees = append(trees, tree)
		}
	}
	return trees, nil
}

// Drop removes folders that PrepareFolders set up together, with everything
// in them. A worker's unsaved work goes on an archive ref first.
func (m *Manager) Drop(ctx context.Context, projectID string, trees ...Worktree) error {
	var all []Worktree
	for _, tree := range trees {
		all = append(all, tree.repositories()...)
	}
	return m.dropSet(ctx, m.set(trees[0].Path), all, projectID)
}

// dropSet removes folders that were set up together, and Git's record of
// each. One Git can't save stays, with the others. They move away in one
// step first: a folder half deleted when the app is killed would be saved
// again, over the work already saved from it.
func (m *Manager) dropSet(ctx context.Context, set string, trees []Worktree, projectID string) error {
	if _, err := os.Lstat(filepath.Join(set, workFile)); err == nil {
		for _, tree := range trees {
			if err := m.archive(ctx, tree, "refs/agentchat/archives/"+projectID+"/"+filepath.Base(set)); err != nil {
				return fmt.Errorf("%s: %w", tree.Path, err)
			}
		}
	}
	gone := filepath.Join(m.root, "gone-"+filepath.Base(set))
	if err := os.Rename(set, gone); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var failure error
	for _, tree := range trees {
		if m.Dropped != nil {
			failure = errors.Join(failure, m.Dropped(tree.Path))
		}
		failure = errors.Join(failure, m.changeWorktrees(ctx, tree.Project.Folder, "remove", "--force", tree.Path))
	}
	return errors.Join(failure, checkscratch.RemoveAll(gone))
}

// archive keeps a folder's work on ref in its repository: a commit of its
// unsaved files, or its last commit when no ref there holds that yet.
func (m *Manager) archive(ctx context.Context, tree Worktree, ref string) error {
	commit, err := m.resolve(ctx, tree.GitDir, "HEAD")
	if err != nil {
		return err
	}
	if intact, err := m.intact(tree.Path); err != nil {
		return err
	} else if intact {
		if commit, err = m.commitUnsaved(ctx, tree, commit); err != nil {
			return err
		}
	}
	holding, err := m.git(ctx, tree.Project.Folder, nil, "for-each-ref", "--count=1", "--contains", commit, "--format=%(refname)")
	if err != nil || len(holding) != 0 {
		return err
	}
	_, err = m.git(ctx, tree.Project.Folder, nil, "update-ref", ref, commit)
	return err
}

// commitUnsaved makes a commit on head of the folder's files, or returns
// head when they are the same.
func (m *Manager) commitUnsaved(ctx context.Context, tree Worktree, head string) (string, error) {
	_, unstaged, err := m.ownChanges(ctx, tree)
	if err != nil {
		return "", err
	}
	if unstaged = slices.DeleteFunc(unstaged, ownRepository); len(unstaged) != 0 {
		if err := m.onPaths(ctx, tree, unstaged, "add"); err != nil {
			return "", err
		}
	}
	files, err := m.lineIn(ctx, tree, "write-tree")
	if err != nil {
		return "", err
	}
	return m.commitTree(ctx, tree.Project.Folder, files, head, "Slop Machine saved this copy's unsaved work")
}

// CacheFolder is the project's folder of package caches, such as Go's
// module cache, shared by its workers and checks. It lives beside the
// project's folders and goes with them.
func (m *Manager) CacheFolder(projectID string) (string, error) {
	name := "cache-" + projectID + unindexed
	if projectID == "" || filepath.Base(name) != name {
		return "", ErrUnsafe
	}
	return filepath.Join(m.root, name), nil
}

// RemoveCache deletes the project's package caches.
func (m *Manager) RemoveCache(projectID string) error {
	cache, err := m.CacheFolder(projectID)
	if err != nil {
		return err
	}
	return checkscratch.RemoveAll(cache)
}
