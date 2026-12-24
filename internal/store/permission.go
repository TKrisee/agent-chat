package store

import (
	"context"
	"database/sql"
)

const allowPermission = "allow_permission"

// PermissionRequest names the one setting a card turns on. The operator's
// answer selects one of two buttons, never the target.
type PermissionRequest struct {
	Kind           string `json:"kind"`
	ProjectID      string `json:"projectId"`
	ServerID       string `json:"serverId,omitempty"`
	Role           string `json:"role,omitempty"`
	ServerRevision string `json:"serverRevision,omitempty"`
	SkillName      string `json:"skillName,omitempty"`
	Programs       string `json:"programs,omitempty"` // names, with spaces between
}

type MCPPermissionServer struct {
	ID, Name, Revision string
	Roles              MCPRoles
}

// MCPPermissionServers lists the connectors and what the project may use.
func (s *Store) MCPPermissionServers(ctx context.Context, projectID string) ([]MCPPermissionServer, error) {
	return queryAll(ctx, s.db, func(row scanner) (MCPPermissionServer, error) {
		var server MCPPermissionServer
		err := row.Scan(&server.ID, &server.Name, &server.Revision, &server.Roles.Lead, &server.Roles.Worker)
		return server, err
	}, `
SELECT m.id,m.name,m.revision,coalesce(pm.lead,0),coalesce(pm.worker,0)
FROM mcp_servers m LEFT JOIN project_mcp pm ON pm.project_id=? AND pm.server_id=m.id
ORDER BY m.name,m.id`, projectID)
}

// permissionTarget is the project a card's setting belongs to. A connector no
// longer in the registry has nothing to turn on.
func permissionTarget(ctx context.Context, tx *sql.Tx, channelID string, req PermissionRequest) (Project, error) {
	if req.Kind == "mcp" {
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM mcp_servers WHERE id=? AND revision=?", req.ServerID, req.ServerRevision).Scan(&exists); err != nil {
			return Project{}, recordError(err)
		}
	}
	project, channel, err := lookupProjectChannel(ctx, tx, req.ProjectID)
	if err != nil {
		return Project{}, err
	}
	if channel.ID != channelID {
		return Project{}, ErrNotFound
	}
	return project, nil
}

// PermissionOn reports whether the setting a card would ask for is on.
func (s *Store) PermissionOn(ctx context.Context, req PermissionRequest) (bool, error) {
	project, _, err := lookupProjectChannel(ctx, s.db, req.ProjectID)
	return req.enabled(project), err
}

func resolvePermission(ctx context.Context, tx *sql.Tx, channelID string, req PermissionRequest, option string) error {
	if option != allowPermission {
		return nil
	}
	project, err := permissionTarget(ctx, tx, channelID, req)
	if err != nil || req.engineAction() || req.enabled(project) {
		return err
	}
	switch req.Kind {
	case "mcp":
		roles := project.MCPServers[req.ServerID]
		roles.Lead = roles.Lead || req.Role == "lead"
		roles.Worker = roles.Worker || req.Role == "worker"
		_, err = tx.ExecContext(ctx, `
INSERT INTO project_mcp(project_id,server_id,lead,worker) VALUES(?,?,?,?)
ON CONFLICT(project_id,server_id) DO UPDATE SET lead=excluded.lead,worker=excluded.worker`,
			project.ID, req.ServerID, roles.Lead, roles.Worker)
	case "push":
		_, err = tx.ExecContext(ctx, "UPDATE projects SET push=? WHERE id=?", PushAllowed, project.ID)
	case "workerCommandsOutsideSandbox":
		_, err = tx.ExecContext(ctx, "UPDATE projects SET checks_outside_sandbox=1 WHERE id=?", project.ID)
	case "useHomeFolder":
		_, err = tx.ExecContext(ctx, "UPDATE projects SET use_home_folder=1 WHERE id=?", project.ID)
	}
	if err != nil {
		return err
	}
	project, _, err = lookupProjectChannel(ctx, tx, project.ID)
	if err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "project.updated", project)
}
