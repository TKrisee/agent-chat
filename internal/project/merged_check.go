package project

import (
	"context"
	"errors"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) checkMergedWarm(ctx context.Context, s *projectState, commit string, spec checkSpec) (checks.Result, error) {
	if superficialCheck(spec.Command) {
		return checks.Result{}, errors.New("merged check must assert behavior")
	}
	if err := e.admitWork(s.Repository.Folder); err != nil {
		return checks.Result{}, err
	}
	request := checks.Request{TreeID: commit, Command: spec.Command, Timeout: time.Duration(spec.Timeout) * time.Second, AllowNetwork: true, Warm: true}
	tree, release, err := e.cfg.Workspaces.AcquireCheck(ctx, s.Repository, commit, func(tree workspace.Worktree) error {
		config, roots, err := e.prepareDeliveryCheckWorkspace(ctx, s, tree)
		request.UseHomeFolder, request.WarmReadRoots = config.UseHomeFolder, roots
		e.bindOutsideCheck(s, &request, config.ChecksOutsideSandbox, []workspace.Worktree{tree})
		return err
	})
	if err != nil {
		return checks.Result{}, err
	}
	settled := false
	defer func() {
		if !settled {
			_ = release(false)
		}
	}()
	request.Worktree = tree.Path
	request.Toolchain = toolchain(tree.Path, spec.Command)
	result, runErr := e.cfg.Checks.Run(ctx, request)
	if request.ChecksOutsideSandbox && result.Passed && !result.OutsideSandbox {
		result.Passed = false
		runErr = errors.Join(runErr, errors.New("planned outside check did not run in its approved mode"))
	}
	if err := e.requireSettledScratch(context.WithoutCancel(ctx), s, tree); err != nil {
		return result, errors.Join(runErr, err)
	}
	if err := release(true); err != nil {
		return result, errors.Join(runErr, err)
	}
	settled = true
	return result, runErr
}

func (e *Engine) bindOutsideCheck(s *projectState, req *checks.Request, approved bool, trees []workspace.Worktree) {
	if !approved {
		return
	}
	req.ChecksOutsideSandbox = true
	req.OutsideAuthorization = e.outsideCheckAuthorization(s.RequesterID, s.ProjectID)
	req.OutsideVerify = func(ctx context.Context) error {
		for _, tree := range trees {
			head, err := e.cfg.Workspaces.WorktreeHead(ctx, tree)
			if err != nil {
				return err
			}
			if head != tree.Base {
				return workspace.ErrStale
			}
		}
		return nil
	}
}

func (e *Engine) prepareDeliveryCheckWorkspace(ctx context.Context, s *projectState, tree workspace.Worktree) (store.ProjectWorkspace, []string, error) {
	settings, err := e.cfg.Store.ProjectWorkspace(ctx, s.RequesterID, s.ProjectID)
	if err != nil {
		return settings, nil, err
	}
	if !settings.ChecksOutsideSandbox {
		return e.prepareCheckoutWorkspace(ctx, s, tree, false)
	}
	var folders []workspace.WarmFolder
	if tree.Project.CommonDir == s.Repository.CommonDir {
		for _, folder := range settings.WarmFolders {
			folders = append(folders, workspace.WarmFolder{Path: folder.Path, Mode: "copy"})
		}
	}
	_, err = e.cfg.Workspaces.PrepareWarmInputs(ctx, tree, folders)
	if err != nil {
		return settings, nil, &mechanicalFailure{phase: "preparing private copies for the outside check", cause: err}
	}
	return settings, nil, nil
}
