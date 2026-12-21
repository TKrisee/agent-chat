package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"golang.org/x/oauth2"
)

const mcpOAuthMigration = `
CREATE TABLE mcp_oauth (
 server_id TEXT PRIMARY KEY REFERENCES mcp_servers(id) ON DELETE CASCADE, target TEXT NOT NULL, data BLOB, required INTEGER NOT NULL DEFAULT 0
);
`

type MCPOAuthCredentials struct {
	Config oauth2.Config
	Token  oauth2.Token
}

func (s *Store) MCPOAuthCredentials(ctx context.Context, id, target string) (*MCPOAuthCredentials, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT data FROM mcp_oauth WHERE server_id=? AND target=?", id, target).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var credential MCPOAuthCredentials
	if err := json.Unmarshal(raw, &credential); err != nil {
		return nil, err
	}
	return &credential, nil
}

func (s *Store) SaveMCPOAuth(ctx context.Context, id, revision, target string, credentials *MCPOAuthCredentials) error {
	var raw []byte
	if credentials != nil {
		var err error
		raw, err = json.Marshal(credentials)
		if err != nil {
			return err
		}
	}
	result, err := s.db.ExecContext(ctx, `
INSERT INTO mcp_oauth (server_id,target,data,required)
SELECT id,?,?,1 FROM mcp_servers WHERE id=? AND revision=?
ON CONFLICT(server_id) DO UPDATE SET target=excluded.target,data=excluded.data,required=1`, target, raw, id, revision)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrNotFound
	}
	return err
}
