package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

func validateWarmFolders(folders []store.WarmFolder) error {
	for i, folder := range folders {
		if !store.RepoPath(folder.Path) {
			return fmt.Errorf("workspace folder %d must be a relative path outside Git's own files", i+1)
		}
		for _, previous := range folders[:i] {
			a, b := strings.ToLower(folder.Path), strings.ToLower(previous.Path)
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return fmt.Errorf("workspace folders cannot overlap")
			}
		}
	}
	return nil
}

func (e *Engine) outsideCheckAuthorization(projectID string, useHome bool) func(context.Context) error {
	return func(ctx context.Context) error {
		settings, err := e.cfg.Store.ProjectWorkspace(ctx, projectID)
		if err != nil {
			return err
		}
		if !settings.ChecksOutsideSandbox {
			return &accessNeed{access: "outside_sandbox"}
		}
		if settings.UseHomeFolder != useHome {
			return errors.New("project home folder access changed. Resume to use the current setting")
		}
		return nil
	}
}
