package store

import (
	"context"
	"strings"
)

// ProjectStatus is what the project's status line says, with its detail.
func (s *Store) ProjectStatus(ctx context.Context, projectID string) (string, error) {
	var text, detail string
	err := s.db.QueryRowContext(ctx, "SELECT status_text,detail FROM projects WHERE id=?", projectID).Scan(&text, &detail)
	return strings.TrimSpace(text + "\n" + detail), recordError(err)
}

// ProjectNames supplies the operator's saved labels without loading any chat,
// repository contents, or runtime settings.
func (s *Store) ProjectNames(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,name FROM projects")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[string]string)
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}
