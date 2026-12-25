package project

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// checkRequest is how commands and checks run in a part's folder.
func (e *Engine) checkRequest(projectID string, tree workspace.Worktree, spec checkSpec) (checks.Request, error) {
	cache, err := e.cfg.Workspaces.CacheFolder(projectID)
	return checks.Request{
		Worktree: tree.Path, Command: spec.Command, Cache: cache, Timeout: time.Duration(spec.Timeout) * time.Second,
		Reads: append(siblingRoots(tree), tree.GitData()...),
	}, err
}

// currentAccess gives a command the access the project has as it starts: the
// operator can change it while an agent works.
func (e *Engine) currentAccess(ctx context.Context, projectID string, req *checks.Request) error {
	settings, err := e.cfg.Store.ProjectWorkspace(ctx, projectID)
	req.UseHomeFolder, req.ChecksOutsideSandbox = settings.UseHomeFolder, settings.ChecksOutsideSandbox
	return err
}

// A command that may take longer than longCommand is a build, a full test or
// a game engine, which keeps several cores busy. Too many at once slow each
// other down until they run out of time, so they take turns.
const longCommand, longestWait = 2 * time.Minute, 10 * time.Minute

// room waits until the computer has room for a command with this time limit.
// The returned function gives the place back.
func (e *Engine) room(ctx context.Context, limit time.Duration) func() {
	if limit <= longCommand {
		return func() {}
	}
	leave := func() { <-e.heavy }
	select {
	case e.heavy <- struct{}{}:
		return leave
	default:
	}
	defer step(ctx, " waits until the computer has room for the next step")()
	select {
	case e.heavy <- struct{}{}:
		return leave
	case <-time.After(longestWait):
	case <-ctx.Done():
	}
	return func() {}
}

// runCheck runs a check on commit, where its folder is. The result keeps the
// output's tail.
func (e *Engine) runCheck(ctx context.Context, projectID, commit string, req checks.Request) (checks.Result, error) {
	if err := e.currentAccess(ctx, projectID, &req); err != nil {
		return checks.Result{}, err
	}
	req.TreeID = commit
	result, err := e.cfg.Checks.Run(ctx, req)
	result.TreeID = commit
	result.Stdout, result.Stderr = learningTail(result.Stdout), learningTail(result.Stderr)
	return result, err
}

// checkAgain runs a finished part's check once more, in its own folder with
// its build caches, moved to commits, which are by repository. A folder that
// was cleaned up while another part built on this one is made anew.
func (e *Engine) checkAgain(ctx context.Context, s *projectState, part partSpec, commits map[string]string) (checks.Result, error) {
	receipt := s.Completed[part.ID]
	tree := receipt.Attempt
	if _, err := os.Stat(tree.Path); errors.Is(err, fs.ErrNotExist) {
		if tree, err = e.partFolder(ctx, s, part); err != nil {
			return checks.Result{}, err
		}
		receipt.Attempt = tree
		s.mu.Lock()
		s.Completed[part.ID] = receipt
		s.mu.Unlock()
	}
	if err := e.cfg.Workspaces.Place(ctx, tree, commits); err != nil {
		return checks.Result{}, err
	}
	req, err := e.checkRequest(s.ProjectID, tree, part.Check)
	if err != nil {
		return checks.Result{}, err
	}
	defer e.room(ctx, req.Timeout)()
	return e.runCheck(ctx, s.ProjectID, commits[tree.Project.CommonDir], req)
}
