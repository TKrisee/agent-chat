package store

import (
	"context"
	"database/sql"
)

const (
	PushInherit = "inherit"
	PushAllowed = "allowed"
	PushDenied  = "denied"
)

const projectPushAllowedSQL = `CASE push WHEN 'allowed' THEN 1 WHEN 'denied' THEN 0
 ELSE coalesce((SELECT json_type(CAST(data AS TEXT),'$.allowPush')='true' FROM operator_settings),0) END`

func validPushPolicy(policy string) bool {
	return policy == PushInherit || policy == PushAllowed || policy == PushDenied
}

// ProjectPushAllowed reads current effective permission before publication.
func (s *Store) ProjectPushAllowed(ctx context.Context, projectID string) (allowed bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT "+projectPushAllowedSQL+" FROM projects WHERE id=?", projectID).Scan(&allowed)
	return allowed, recordError(err)
}

func publishInheritedPushPreferences(ctx context.Context, tx *sql.Tx) error {
	projects, err := listProjects(ctx, tx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		if project.Push != PushInherit {
			continue
		}
		var channel string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM channels WHERE project_id=? AND kind='project' AND part_id IS NULL", project.ID).Scan(&channel); err != nil {
			return recordError(err)
		}
		if err := addEvent(ctx, tx, channel, "project.updated", project); err != nil {
			return err
		}
	}
	return nil
}
