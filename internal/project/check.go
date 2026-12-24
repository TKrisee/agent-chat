package project

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

// checkRequest is how commands and checks run in a part's folder.
func (e *Engine) checkRequest(projectID string, tree workspace.Worktree, spec checkSpec, settings store.ProjectWorkspace) (checks.Request, error) {
	cache, err := e.cfg.Workspaces.CacheFolder(projectID)
	req := checks.Request{
		Worktree: tree.Path, Command: spec.Command, Cache: cache, Timeout: time.Duration(spec.Timeout) * time.Second,
		Reads:         append(siblingRoots(tree), tree.GitData()...),
		UseHomeFolder: settings.UseHomeFolder, ChecksOutsideSandbox: settings.ChecksOutsideSandbox,
	}
	if req.ChecksOutsideSandbox {
		req.OutsideAuthorization = e.outsideCheckAuthorization(projectID, req.UseHomeFolder)
	}
	return req, err
}

// runCheck runs a check on commit, where its folder is. The result keeps the
// output's tail.
func (e *Engine) runCheck(ctx context.Context, commit string, req checks.Request) (checks.Result, error) {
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
	settings, err := e.cfg.Store.ProjectWorkspace(ctx, s.ProjectID)
	if err != nil {
		return checks.Result{}, err
	}
	req, err := e.checkRequest(s.ProjectID, tree, part.Check, settings)
	if err != nil {
		return checks.Result{}, err
	}
	return e.runCheck(ctx, commits[tree.Project.CommonDir], req)
}
