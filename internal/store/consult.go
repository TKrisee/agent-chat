package store

import "context"

// ConsultInputSequence also detects edits to already consumed operator inputs.
func (s *Store) ConsultInputSequence(ctx context.Context, projectID string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(e.seq),0) FROM events e JOIN channels c ON c.id=e.channel_id
 WHERE c.project_id=? AND e.type IN ('message.created','message.updated')
 AND json_extract(CAST(e.data AS TEXT),'$.author.kind')='operator'`, projectID).Scan(&seq)
	return seq, err
}
