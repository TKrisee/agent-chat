package project

import (
	"context"
	"slices"

	"github.com/TKrisee/slop-machine/internal/workspace"
)

// preparePartAttempt gives a part its own folder and saves it.
func (e *Engine) preparePartAttempt(ctx context.Context, s *projectState, part partSpec) (workspace.Worktree, error) {
	tree, err := e.partFolder(ctx, s, part)
	if err == nil && ctx.Err() != nil { // the plan may have dropped the part meanwhile
		e.dropCopy(ctx, s, tree)
		err = ctx.Err()
	}
	if err != nil {
		return tree, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Attempts[part.ID] = tree
	return tree, e.saveLocked(ctx, s)
}

// partFolder makes a folder of the project a part changes, with the part's
// submodules. In a multi-folder project the other folders come along beside
// it, read-only, at their combined tips.
func (e *Engine) partFolder(ctx context.Context, s *projectState, part partSpec) (workspace.Worktree, error) {
	member, err := s.member(part.Folder)
	if err != nil {
		return workspace.Worktree{}, err
	}
	if err := e.admitWork(member.Repository.Folder); err != nil {
		s.waitForDrops() // they may free enough
		if err := e.admitWork(member.Repository.Folder); err != nil {
			return workspace.Worktree{}, err
		}
	}
	s.mu.Lock()
	members := slices.Clone(s.Members)
	s.mu.Unlock()
	var folders []workspace.Checkout
	for _, other := range members {
		base, err := e.cfg.Workspaces.InternalTip(ctx, other.Repository)
		if err != nil {
			return workspace.Worktree{}, err
		}
		folder := workspace.Checkout{Project: other.Repository, Commit: base}
		if other.ID == member.ID {
			folder.Submodules = selectedSubmodules(part)
			folders = slices.Insert(folders, 0, folder)
		} else {
			folders = append(folders, folder)
		}
	}
	tree, err := e.cfg.Workspaces.PrepareWork(ctx, folders)
	for i, child := range tree.Submodules {
		tree.Submodules[i].ReadOnly = !slices.Contains(part.Submodules, child.Path)
	}
	return tree, err
}

// siblingRoots are the read-only sibling folders a part's worker reads.
func siblingRoots(tree workspace.Worktree) []string {
	var roots []string
	for _, sibling := range tree.Siblings {
		roots = append(roots, sibling.Path)
	}
	return roots
}
