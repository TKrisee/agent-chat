package project

import (
	"context"
	"fmt"
	"os"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) preparePartAttempt(ctx context.Context, s *projectState, part partSpec) (workspace.Worktree, error) {
	member, err := s.member(part.Folder)
	if err != nil {
		return workspace.Worktree{}, err
	}
	if err := e.admitWork(member.Repository.Folder); err != nil {
		return workspace.Worktree{}, err
	}
	if len(s.Members) < 2 {
		base, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
		if err != nil {
			return workspace.Worktree{}, err
		}
		return e.cfg.Workspaces.PrepareRecorded(ctx, member.Repository, base, func(tree workspace.Worktree) error {
			s.Attempts[part.ID] = tree
			return e.save(ctx, s, "")
		})
	}
	selected := -1
	var members []workspace.CompositeMember
	for i, input := range s.Members {
		tip, err := e.cfg.Workspaces.InternalTip(ctx, input.Repository)
		if err != nil {
			return workspace.Worktree{}, err
		}
		members = append(members, workspace.CompositeMember{Project: input.Repository, Base: tip})
		if input.ID == member.ID {
			selected = i
		}
	}
	if selected < 0 {
		return workspace.Worktree{}, fmt.Errorf("worker attempt has no writable member")
	}
	if previous, ok := s.ActiveComposites[part.ID]; ok {
		e.retirePartComposite(ctx, s, part.ID, previous)
	}
	composite, err := e.cfg.Workspaces.PrepareComposite(ctx, members, func(composite workspace.Composite) error {
		if s.ActiveComposites == nil {
			s.ActiveComposites = make(map[string]workspace.Composite)
		}
		s.ActiveComposites[part.ID] = composite
		return e.save(ctx, s, "")
	})
	if err != nil {
		return workspace.Worktree{}, err
	}
	tree := composite.Members[selected]
	s.Attempts[part.ID] = tree
	return tree, e.save(ctx, s, "")
}

func (e *Engine) partSiblingRoots(ctx context.Context, s *projectState, id string, target workspace.Worktree) ([]string, error) {
	if target.Composite == "" {
		return nil, nil
	}
	composite, ok := s.ActiveComposites[id]
	if !ok || composite.Root != target.Composite {
		return nil, fmt.Errorf("worker checkout lacks its composite journal")
	}
	outside, err := e.cfg.Workspaces.OutsideLinks(ctx, composite)
	if err != nil {
		return nil, err
	}
	if len(outside) > 0 {
		return nil, fmt.Errorf("a project link leaves the composite or cannot be resolved; use only the selected project folders")
	}
	var roots []string
	for _, tree := range composite.Members {
		if tree.Path != target.Path {
			roots = append(roots, tree.Path)
		}
	}
	return roots, nil
}

func (e *Engine) verifyPartSiblings(ctx context.Context, s *projectState, id string, target workspace.Worktree) error {
	if target.Composite == "" {
		return nil
	}
	composite, ok := s.ActiveComposites[id]
	if !ok || composite.Root != target.Composite {
		return fmt.Errorf("worker checkout lacks its composite journal")
	}
	for _, tree := range composite.Members {
		if tree.Path == target.Path {
			continue
		}
		head, err := e.cfg.Workspaces.WorktreeHead(ctx, tree)
		if err != nil || head != tree.Base {
			return fmt.Errorf("a read-only sibling's checkout moved")
		}
		paths, err := e.cfg.Workspaces.ChangedPaths(ctx, tree)
		if err != nil || len(paths) != 0 {
			return fmt.Errorf("a read-only sibling's files changed")
		}
		ignored, err := e.cfg.Workspaces.HasIgnoredOutputs(ctx, tree)
		if err != nil || ignored {
			return fmt.Errorf("a read-only sibling's ignored files changed")
		}
	}
	return nil
}

func (e *Engine) retirePartComposite(ctx context.Context, s *projectState, id string, composite workspace.Composite) {
	delete(s.ActiveComposites, id)
	if _, err := os.Lstat(composite.Root); os.IsNotExist(err) {
		return
	}
	for i, tree := range composite.Members {
		head, headErr := e.cfg.Workspaces.WorktreeHead(ctx, tree)
		files, filesErr := e.cfg.Workspaces.ChangedPaths(ctx, tree)
		ignored, ignoredErr := e.cfg.Workspaces.HasIgnoredOutputs(ctx, tree)
		if headErr != nil || filesErr != nil || ignoredErr != nil || head != tree.Base || len(files) != 0 || ignored {
			s.RetainedComposites = append(s.RetainedComposites, composite)
			return
		}
		composite.Members[i] = settled(tree, head)
	}
	s.CompositeCleanup = append(s.CompositeCleanup, composite)
}
