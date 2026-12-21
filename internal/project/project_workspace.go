package project

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func validateWarmFolders(folders []store.WarmFolder) error {
	if len(folders) > 32 {
		return fmt.Errorf("select no more than 32 workspace folders")
	}
	for i, folder := range folders {
		name := folder.Path
		if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) || path.Clean(name) != name || strings.ContainsAny(name, "\\\x00\r\n") || (folder.Mode != "copy" && folder.Mode != "link") {
			return fmt.Errorf("workspace folder %d must be a relative path with copy or link mode", i+1)
		}
		for _, component := range strings.Split(name, "/") {
			if strings.EqualFold(component, ".git") {
				return fmt.Errorf("workspace folders cannot include Git metadata")
			}
		}
		for _, previous := range folders[:i] {
			a, b := strings.ToLower(name), strings.ToLower(previous.Path)
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return fmt.Errorf("workspace folders cannot overlap")
			}
		}
	}
	return nil
}

func (e *Engine) noteWorkspaceCheckFailure(ctx context.Context, s *projectState, part string, result checks.Result) error {
	if result.Passed || result.ExitCode == nil || *result.ExitCode == 0 || result.TreeID == "" {
		return nil
	}
	_, err := e.cfg.Store.RecordHomeCheckFailure(ctx, s.ProjectID, s.Plan.Revision, part, result.TreeID)
	return err
}

func (e *Engine) verifyPlanWarmFolders(ctx context.Context, repo workspace.Project, next *plan) error {
	if next == nil || next.Workspace == nil || len(next.Workspace.Folders) == 0 {
		return nil
	}
	folders := make([]workspace.WarmFolder, 0, len(next.Workspace.Folders))
	for _, folder := range next.Workspace.Folders {
		folders = append(folders, workspace.WarmFolder{Path: folder.Path, Mode: folder.Mode})
	}
	return e.cfg.Workspaces.ValidateWarmFolders(ctx, repo, folders)
}

func (e *Engine) outsideCheckAuthorization(principal, projectID string) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if principal != store.OperatorID || projectID == "" || e.cfg.Store == nil {
			return errors.New("outside-sandbox checks require operator approval in Project settings")
		}
		settings, err := e.cfg.Store.ProjectWorkspace(ctx, principal, projectID)
		if err != nil || !settings.ChecksOutsideSandbox {
			return errors.New("outside-sandbox checks are off for this project. Only the operator can enable them in Project settings")
		}
		return nil
	}
}
