package project

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

type revisionAdvance struct {
	Expected string
	Commits  []string
	Scratch  []workspace.Worktree
	Members  []memberRevisionAdvance
}

type memberRevisionAdvance struct {
	Repository       workspace.Project
	Anchor, Expected string
	Commits          []string
}

// stageRevision rebuilds only when an already integrated part is canceled.
// The original private tip remains until the revised plan and replacement chain
// are written together. An affected attempt is retained for diagnosis.
func (e *Engine) stageRevision(ctx context.Context, s *projectState, next plan) error {
	kept := make(map[string]bool, len(next.Changes.Keep))
	for _, id := range next.Changes.Keep {
		kept[id] = true
	}
	dropped := false
	for id := range s.Completed {
		dropped = dropped || !kept[id]
	}
	if !dropped {
		return nil
	}

	members := s.Members
	if len(members) == 0 {
		members = []memberState{{Repository: s.Repository, Anchor: s.Anchor}}
	}
	replacement := make(map[string]partReceipt, len(kept))
	intent := &revisionAdvance{}
	for _, member := range members {
		receipts := make(map[string]partReceipt)
		changed := false
		for id, receipt := range s.Completed {
			if receipt.Integration.Worktree.Project == member.Repository || (len(members) == 1 && receipt.Integration.Worktree.Project == (workspace.Project{})) {
				receipts[id] = receipt
				changed = changed || !kept[id]
			}
		}
		if !changed {
			continue
		}
		expected, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
		if err != nil {
			return err
		}
		order, err := integrationOrder(receipts, member.Anchor, expected)
		if err != nil {
			return err
		}
		base := member.Anchor
		advance := memberRevisionAdvance{Repository: member.Repository, Anchor: member.Anchor, Expected: expected}
		for _, old := range order {
			if !kept[old.ID] {
				continue
			}
			integration, err := e.cfg.Workspaces.CombineAt(ctx, member.Repository, base, old.Integration.Commit, func(tree workspace.Worktree) error {
				retain(s, tree)
				return e.save(ctx, s, "")
			})
			if err != nil {
				return fmt.Errorf("replaying retained part %s onto the revised milestone: %w", old.ID, err)
			}
			var retained partSpec
			for _, part := range next.Parts {
				if part.ID == old.ID {
					retained = part
					break
				}
			}
			if retained.ID == "" || !old.WorkerObservedProof || !successfulNarrowCheck(old.Check, old.AttemptHead, retained.Check.Command) {
				return fmt.Errorf("retained part %s requires fresh worker proof after reconciliation", old.ID)
			}
			if len(next.Parts) == 1 {
				oldTree, err := e.cfg.Workspaces.CommitTree(ctx, member.Repository, old.AttemptHead)
				if err != nil {
					return err
				}
				newTree, err := e.cfg.Workspaces.CommitTree(ctx, member.Repository, integration.Commit)
				if err != nil {
					return err
				}
				if oldTree != newTree {
					return fmt.Errorf("retained part %s requires fresh worker proof after reconciliation", old.ID)
				}
			}
			old.Integration = integration
			replacement[old.ID] = old
			advance.Commits = append(advance.Commits, integration.Commit)
			base = integration.Commit
		}
		intent.Members = append(intent.Members, advance)
	}
	// The caller journals the pending ref advance together with the new plan.
	s.RevisionAdvance = intent
	for id, receipt := range replacement {
		s.Completed[id] = receipt
		intent.Scratch = append(intent.Scratch, settled(receipt.Integration.Worktree, receipt.Integration.Commit))
	}
	return nil
}

func integrationOrder(receipts map[string]partReceipt, anchor, tip string) ([]partReceipt, error) {
	byCommit := make(map[string]partReceipt, len(receipts))
	for _, item := range receipts {
		byCommit[item.Integration.Commit] = item
	}
	order := make([]partReceipt, 0, len(byCommit))
	for tip != anchor {
		item, ok := byCommit[tip]
		if !ok {
			return nil, errors.New("private integration tip is outside the recorded part chain")
		}
		delete(byCommit, tip)
		order = append(order, item)
		tip = item.Integration.Worktree.Base
	}
	if len(byCommit) > 0 {
		return nil, errors.New("recorded parts do not match the private integration chain")
	}
	slices.Reverse(order)
	return order, nil
}

func (e *Engine) finishRevision(ctx context.Context, s *projectState) error {
	intent := s.RevisionAdvance
	if intent == nil {
		return nil
	}
	members := intent.Members
	if len(members) == 0 {
		members = []memberRevisionAdvance{{Repository: s.Repository, Anchor: s.Anchor, Expected: intent.Expected, Commits: intent.Commits}}
	}
	for _, member := range members {
		if err := e.cfg.Workspaces.AdvanceRevision(ctx, member.Repository, member.Anchor, member.Expected, member.Commits); err != nil {
			return err
		}
	}
	for _, tree := range intent.Scratch {
		s.Retained = slices.DeleteFunc(s.Retained, func(retained workspace.Worktree) bool { return retained.Path == tree.Path })
		s.Cleanup = append(s.Cleanup, tree)
	}
	s.RevisionAdvance = nil
	return e.save(ctx, s, "")
}
