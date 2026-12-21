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

var ErrMCPSignInRequired = errors.New("MCP sign-in required")

func (s *Store) MCPOAuthCredentials(ctx context.Context, id, target string) (*MCPOAuthCredentials, error) {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	var ref string
	var legacy, required bool
	err := s.db.QueryRowContext(ctx, "SELECT credential_ref,data IS NOT NULL,required FROM mcp_oauth WHERE server_id=? AND target=?", id, target).Scan(&ref, &legacy, &required)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if legacy {
		return nil, ErrMCPCredentialsLocked
	}
	if ref == "" {
		if required {
			return nil, ErrMCPSignInRequired
		}
		return nil, nil
	}
	var credential MCPOAuthCredentials
	if err := s.loadCredential(ctx, ref, &credential); err != nil {
		return nil, err
	}
	return &credential, nil
}

func (s *Store) SaveMCPOAuth(ctx context.Context, id, revision, target string, credentials *MCPOAuthCredentials) error {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	defer s.cleanupCredentials()
	var ref string
	if credentials != nil {
		raw, err := json.Marshal(credentials)
		if err != nil {
			return err
		}
		ref, err = s.stageCredential(ctx, raw)
		if err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := retireCredentials(ctx, tx, id, false, true); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO mcp_oauth (server_id,target,credential_ref,required)
SELECT id,?,?,1 FROM mcp_servers WHERE id=? AND revision=? AND json_extract(data,'$.URL')=?
ON CONFLICT(server_id) DO UPDATE SET target=excluded.target,data=NULL,credential_ref=excluded.credential_ref,required=1`, target, ref, id, revision, target)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrNotFound
	}
	if err := adoptCredential(ctx, tx, ref); err != nil {
		return err
	}
	return tx.Commit()
}
