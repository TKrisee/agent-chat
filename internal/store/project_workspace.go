package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

const workspaceMigration = `
ALTER TABLE projects ADD COLUMN use_home_folder BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN warm_folders BLOB;
CREATE TABLE home_check_failures (
 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL, ticket TEXT NOT NULL, part TEXT NOT NULL, tree TEXT NOT NULL
);
PRAGMA user_version=14;
`

type WarmFolder struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

type ProjectWorkspace struct {
	ChecksOutsideSandbox bool         `json:"checksOutsideSandbox"`
	UseHomeFolder        bool         `json:"useHomeFolder"`
	WarmFolders          []WarmFolder `json:"warmFolders,omitempty"`
}

func (s *Store) ProjectWorkspace(ctx context.Context, principal, projectID string) (ProjectWorkspace, error) {
	project, err := scanProject(s.db.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE id=? AND owner_id=?", projectID, principal))
	return project.ProjectWorkspace, err
}

func setWorkspaceFolders(ctx context.Context, tx *sql.Tx, projectID string, folders []WarmFolder) error {
	var principal string
	if err := tx.QueryRowContext(ctx, "SELECT owner_id FROM projects WHERE id=?", projectID).Scan(&principal); err != nil {
		return recordError(err)
	}
	project, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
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
	if err := addEvent(ctx, tx, channel.ID, principal, "project.updated", project); err != nil {
		return err
	}
	return nil
}

func (s *Store) RecordHomeCheckFailure(ctx context.Context, projectID string, revision int, part, tree string) (string, error) {
	if projectID == "" || revision < 1 || part == "" || tree == "" {
		return "", ErrInvalid
	}
	ticket := rand.Text()
	_, err := s.db.ExecContext(ctx, `INSERT INTO home_check_failures(project_id,revision,ticket,part,tree) VALUES(?,?,?,?,?)
 ON CONFLICT(project_id) DO UPDATE SET revision=excluded.revision,ticket=excluded.ticket,part=excluded.part,tree=excluded.tree`, projectID, revision, ticket, part, tree)
	return ticket, err
}

func resolveHomePermission(ctx context.Context, tx *sql.Tx, principal, channelID, ticket, option string) error {
	if principal != OperatorID || (option != "allow_project_home" && option != "keep_private_home") {
		return ErrInvalid
	}
	var projectID string
	err := tx.QueryRowContext(ctx, `SELECT p.id FROM projects p JOIN channels c ON c.project_id=p.id
 JOIN home_check_failures f ON f.project_id=p.id AND f.revision=p.rev
 WHERE c.id=? AND c.kind='project' AND p.owner_id=? AND f.ticket=?`, channelID, principal, ticket).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM home_check_failures WHERE project_id=?", projectID); err != nil {
		return err
	}
	if option == "keep_private_home" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET use_home_folder=1 WHERE id=?", projectID); err != nil {
		return err
	}
	project, _, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, principal, "project.updated", project)
}

func (s *Store) HomeCheckFailure(ctx context.Context, principal, projectID string, revision int) (string, error) {
	var ticket string
	err := s.db.QueryRowContext(ctx, `SELECT f.ticket FROM home_check_failures f JOIN projects p ON p.id=f.project_id
 WHERE p.id=? AND p.owner_id=? AND p.use_home_folder=0 AND f.revision=?`, projectID, principal, revision).Scan(&ticket)
	return ticket, recordError(err)
}

const outsideChecksMigration = `
ALTER TABLE projects ADD COLUMN checks_outside_sandbox BOOLEAN NOT NULL DEFAULT 0;
PRAGMA user_version=16;
`
