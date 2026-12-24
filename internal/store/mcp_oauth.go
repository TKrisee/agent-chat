package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"

	"golang.org/x/oauth2"
)

type MCPOAuthCredentials struct {
	Config oauth2.Config
	Token  oauth2.Token
}

var ErrMCPSignInRequired = errors.New("MCP sign-in required")

const mcpAtTarget = " WHERE m.id=? AND json_extract(m.data,'$.URL')=?"

// MCPOAuthCredentials is nil for a server that never asked for a sign-in.
func (s *Store) MCPOAuthCredentials(ctx context.Context, id, target string) (*MCPOAuthCredentials, error) {
	rows, err := s.mcpRows(ctx, mcpAtTarget, id, target)
	if err != nil || len(rows) == 0 || rows[0].meta.SignedIn == nil {
		return nil, err
	}
	if !rows[0].meta.signedIn() {
		return nil, ErrMCPSignInRequired
	}
	values, err := s.loadMCPValues(ctx, id)
	return values.OAuth, err
}

// SaveMCPOAuth keeps the sign-in to a server that is still at target. Without
// credentials the server needs a new one.
func (s *Store) SaveMCPOAuth(ctx context.Context, id, target string, credentials *MCPOAuthCredentials) error {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	rows, err := s.mcpRows(ctx, mcpAtTarget, id, target)
	if err != nil {
		return err
	}
	if len(rows) == 0 || rows[0].meta.static() {
		return ErrNotFound
	}
	meta := rows[0].meta
	if credentials != nil {
		err = s.saveMCPValues(ctx, id, mcpValues{OAuth: credentials})
	} else if meta.signedIn() {
		err = s.removeMCPValues(ctx, id)
	}
	if err != nil {
		return err
	}
	signedIn, before := credentials != nil, meta.SignedIn
	meta.SignedIn = &signedIn
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	defer s.wakeForAccess()
	return s.write(ctx, func(tx *sql.Tx) error {
		save := func() error {
			_, err := tx.ExecContext(ctx, "UPDATE mcp_servers SET data=? WHERE id=?", data, id)
			return err
		}
		if before != nil && *before == signedIn {
			return save()
		}
		if signedIn { // else after the news, which skips a server that waits for a sign-in
			if err := save(); err != nil {
				return err
			}
		}
		projects, err := readRecords[string](ctx, tx, "SELECT json_quote(project_id) FROM project_mcp WHERE server_id=? ORDER BY project_id", id)
		if err != nil {
			return err
		}
		for _, projectID := range projects {
			project, channel, err := lookupProjectChannel(ctx, tx, projectID)
			if err != nil {
				return err
			}
			had, has := maps.Clone(project.MCPServers), project.MCPServers
			delete(had, id)
			if !signedIn {
				had, has = has, had
			}
			project.MCPServers = has
			if err := announceMCP(ctx, tx, project, channel.ID, had); err != nil {
				return err
			}
		}
		if !signedIn {
			return save()
		}
		return nil
	})
}

// MCPSignedInServer is a server at target with an OAuth sign-in.
func (s *Store) MCPSignedInServer(ctx context.Context, target string) (string, error) {
	rows, err := s.mcpRows(ctx, " WHERE json_extract(m.data,'$.URL')=? AND json_extract(m.data,'$.SignedIn') ORDER BY m.id", target)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", ErrMCPSignInRequired
	}
	return rows[0].id, nil
}
