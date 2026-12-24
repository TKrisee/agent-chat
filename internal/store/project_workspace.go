package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
)

type WarmFolder struct {
	Path string `json:"path"`
}

type ProjectWorkspace struct {
	ChecksOutsideSandbox bool         `json:"checksOutsideSandbox"`
	UseHomeFolder        bool         `json:"useHomeFolder"`
	WarmFolders          []WarmFolder `json:"warmFolders,omitempty"`
}

func (s *Store) ProjectWorkspace(ctx context.Context, projectID string) (ProjectWorkspace, error) {
	project, err := scanProject(s.db.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID))
	return project.ProjectWorkspace, err
}

func setWorkspaceFolders(ctx context.Context, tx *sql.Tx, projectID string, folders []WarmFolder) error {
	project, channel, err := lookupProjectChannel(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if slices.Equal(project.WarmFolders, folders) {
		return nil
	}
	data, err := json.Marshal(folders)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE projects SET warm_folders=? WHERE id=?", data, projectID); err != nil {
		return err
	}
	project.WarmFolders = folders
	if err := addEvent(ctx, tx, channel.ID, "project.updated", project); err != nil {
		return err
	}
	return nil
}
