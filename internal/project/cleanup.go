package project

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func settled(tree workspace.Worktree, head string) workspace.Worktree {
	tree.SettledHead = head
	return tree
}

// Reconcile only the explicitly settled journal. Attempts, retained work and
// candidates awaiting publication remain intact; any unconfirmed provider
// termination prevents even the project's old cleanup from being replayed.
func (e *Engine) reconcileCleanup(ctx context.Context) error {
	states, err := e.load(ctx)
	if err != nil {
		return err
	}
	for _, s := range states {
		if (len(s.Cleanup) == 0 && len(s.CompositeCleanup) == 0) || len(s.InFlight) > 0 || s.Quarantine != "" {
			continue
		}
		if err := e.flushCleanup(ctx, s); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			notice := "Scratch cleanup held: " + strings.SplitN(err.Error(), "\n", 2)[0]
			if s.CleanupNotice == notice {
				continue
			}
			s.CleanupNotice = notice
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
			if err := e.post(ctx, s, notice); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) flushCleanup(ctx context.Context, s *projectState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Cleanup) == 0 && len(s.CompositeCleanup) == 0 {
		return nil
	}
	if len(s.InFlight) > 0 || s.Quarantine != "" {
		return errors.New("unverified provider termination prevents scratch cleanup")
	}
	var pending []workspace.Worktree
	var failure error
	for _, tree := range s.Cleanup {
		if err := e.removeSettled(ctx, tree); err != nil {
			pending = append(pending, tree)
			failure = errors.Join(failure, err)
		}
	}
	s.Cleanup = pending
	var composites []workspace.Composite
	for _, composite := range s.CompositeCleanup {
		if err := e.cfg.Workspaces.RemoveComposite(ctx, composite); err != nil {
			composites = append(composites, composite)
			failure = errors.Join(failure, err)
		}
	}
	s.CompositeCleanup = composites
	if failure == nil {
		s.CleanupNotice = ""
	}
	return errors.Join(failure, e.saveLocked(ctx, s, ""))
}

// The check executor has returned and the caller verified no runtime scratch
// remains. Record the expected checkout before attempting removal, even when
// the check's own context was cancelled.
func (e *Engine) cleanupChecked(ctx context.Context, s *projectState, tree workspace.Worktree, checkOutput bool) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tree = settled(tree, tree.Base)
	tree.SettledCheck = checkOutput
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Cleanup = append(s.Cleanup, tree)
	if err := e.saveLocked(cleanup, s, ""); err != nil {
		return err
	}
	// An unrelated in-flight worker does not own this detached check tree.
	if s.Quarantine != "" {
		return errors.New("unknown provider state prevents scratch cleanup")
	}
	if err := e.removeSettled(cleanup, tree); err != nil {
		return err
	}
	s.Cleanup = s.Cleanup[:len(s.Cleanup)-1]
	return e.saveLocked(cleanup, s, "")
}

func (e *Engine) removeSettled(ctx context.Context, tree workspace.Worktree) error {
	if tree.SettledCheck {
		return e.cfg.Workspaces.RemoveSettledCheck(ctx, tree)
	}
	return e.cfg.Workspaces.RemoveSettled(ctx, tree)
}
