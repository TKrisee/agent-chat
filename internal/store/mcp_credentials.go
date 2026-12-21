package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/TKrisee/agent-chat/internal/credential"
)

var ErrMCPCredentialsLocked = fmt.Errorf("MCP credentials locked: %w", credential.ErrUnavailable)

const mcpCredentialMigration = `
ALTER TABLE mcp_oauth ADD COLUMN credential_ref TEXT NOT NULL DEFAULT '';
CREATE TABLE mcp_credential_cleanup (ref TEXT PRIMARY KEY);
CREATE TABLE mcp_scrub_pending (vacuum INTEGER NOT NULL);
INSERT INTO mcp_scrub_pending VALUES(1);
PRAGMA user_version=17;
`

// Only this projection is written to SQLite. Legacy Env and Headers are
// recognized on read for migration and for displaying locked key names.
type mcpMetadata struct {
	Command    string
	Args       []string
	URL        string
	EnvKeys    []string `json:",omitempty"`
	HeaderKeys []string `json:",omitempty"`
	Ref        string   `json:",omitempty"`
}

type mcpValues struct {
	Env     map[string]string `json:",omitempty"`
	Headers map[string]string `json:",omitempty"`
}

func decodeMCP(data []byte) (mcpMetadata, mcpValues, error) {
	var row struct {
		mcpMetadata
		mcpValues
	}
	if json.Unmarshal(data, &row) != nil {
		return mcpMetadata{}, mcpValues{}, ErrInvalid
	}
	if len(row.Env)+len(row.Headers) != 0 {
		row.EnvKeys, row.HeaderKeys = mcpKeys(row.Env), mcpKeys(row.Headers)
		row.Ref = ""
	}
	return row.mcpMetadata, row.mcpValues, nil
}

func (s *Store) hydrateMCP(ctx context.Context, meta mcpMetadata) (mcpRecord, error) {
	record := mcpRecord{Command: meta.Command, Args: meta.Args, URL: meta.URL}
	if meta.Ref == "" && len(meta.EnvKeys)+len(meta.HeaderKeys) == 0 {
		return record, nil
	}
	var values mcpValues
	if err := s.loadCredential(ctx, meta.Ref, &values); err != nil {
		return mcpRecord{}, err
	}
	if !slices.Equal(meta.EnvKeys, mcpKeys(values.Env)) || !slices.Equal(meta.HeaderKeys, mcpKeys(values.Headers)) {
		return mcpRecord{}, ErrMCPCredentialsLocked
	}
	record.Env, record.Headers = values.Env, values.Headers
	return record, nil
}

func (s *Store) loadCredential(ctx context.Context, ref string, dest any) error {
	if ref == "" {
		return ErrMCPCredentialsLocked
	}
	raw, err := s.vault.Load(ctx, ref)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || json.Unmarshal(raw, dest) != nil {
		return ErrMCPCredentialsLocked
	}
	return nil
}

// mcpMu serializes all reference changes and reads. Journal the reference
// before any native write. A crash or rollback leaves the cleanup entry in
// place. On success the transaction adopts it and queues displaced refs.
func (s *Store) stageCredential(ctx context.Context, raw []byte) (string, error) {
	var journalErr error
	ref, err := s.vault.SaveStaged(ctx, raw, func(ref string) error {
		_, journalErr = s.db.ExecContext(ctx, "INSERT INTO mcp_credential_cleanup(ref) VALUES(?)", ref)
		return journalErr
	})
	if journalErr != nil {
		return "", journalErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrMCPCredentialsLocked
	}
	return ref, nil
}

func adoptCredential(ctx context.Context, tx *sql.Tx, ref string) error {
	if ref == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM mcp_credential_cleanup WHERE ref=?", ref)
	return err
}

func retireCredentials(ctx context.Context, tx *sql.Tx, id string, static, oauth bool) error {
	// An explicit reset, replacement or removal can retire a legacy row
	// whose startup migration could not access the credential store.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO mcp_scrub_pending SELECT 0 WHERE
 EXISTS(SELECT 1 FROM mcp_servers WHERE id=? AND ? AND
   (json_type(data,'$.Env')='object' OR json_type(data,'$.Headers')='object'))
 OR EXISTS(SELECT 1 FROM mcp_oauth WHERE server_id=? AND ? AND data IS NOT NULL)`, id, static, id, oauth); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO mcp_credential_cleanup(ref)
 SELECT json_extract(data,'$.Ref') FROM mcp_servers WHERE id=? AND ? AND coalesce(json_extract(data,'$.Ref'),'')<>''
 UNION SELECT credential_ref FROM mcp_oauth WHERE server_id=? AND ? AND credential_ref<>''`, id, static, id, oauth)
	return err
}

// Called after the transaction ends, including on rollback. Best effort:
// retain failed deletions for the next start, even if the request was canceled.
func (s *Store) cleanupCredentials() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A busy checkpoint leaves its durable marker for startup.
	_ = s.scrubMCPCredentials(ctx)
	rows, err := s.db.QueryContext(ctx, "SELECT ref FROM mcp_credential_cleanup")
	if err != nil {
		return
	}
	var refs []string
	for rows.Next() {
		var ref string
		if rows.Scan(&ref) != nil {
			rows.Close()
			return
		}
		refs = append(refs, ref)
	}
	rows.Close()
	for _, ref := range refs {
		if err := s.vault.Remove(ctx, ref); err == nil {
			_, _ = s.db.ExecContext(ctx, "DELETE FROM mcp_credential_cleanup WHERE ref=?", ref)
		}
	}
}

// A legacy row is its own durable retry marker. It stays locked until a
// verified vault write and the SQLite swap have both succeeded.
func (s *Store) prepareMCPCredentials(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT id,data,0,'' FROM mcp_servers
 UNION ALL SELECT server_id,data,1,target FROM mcp_oauth WHERE data IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type legacy struct {
		id, target string
		data       []byte
		oauth      bool
	}
	var pending []legacy
	for rows.Next() {
		var row legacy
		if err := rows.Scan(&row.id, &row.data, &row.oauth, &row.target); err != nil {
			return err
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	defer s.cleanupCredentials()
	for _, row := range pending {
		if err := s.migrateCredential(ctx, row.id, row.target, row.data, row.oauth); err != nil && !errors.Is(err, ErrMCPCredentialsLocked) {
			return err
		}
	}
	if err := s.scrubMCPCredentials(ctx); err != nil {
		return err
	}
	// Touch existing references while the app is still in foreground startup.
	// An unavailable vault marks affected servers locked without blocking chat.
	_, err = s.MCPServers(ctx)
	return err
}

func (s *Store) migrateCredential(ctx context.Context, id, target string, data []byte, oauth bool) error {
	var meta mcpMetadata
	var raw []byte
	if oauth {
		var credentials MCPOAuthCredentials
		if target == "" || json.Unmarshal(data, &credentials) != nil || credentials.Provider != "" {
			return ErrMCPCredentialsLocked
		}
		var err error
		raw, err = marshalBoundMCPOAuth(id, target, &credentials)
		if err != nil {
			return err
		}
	} else {
		def, values, err := decodeMCP(data)
		if err != nil || len(values.Env)+len(values.Headers) == 0 {
			return err
		}
		meta = def
		raw, err = json.Marshal(values)
		if err != nil {
			return err
		}
	}
	// Vault.SaveStaged reads back and verifies every byte before returning.
	ref, err := s.stageCredential(ctx, raw)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var result sql.Result
	if oauth {
		result, err = tx.ExecContext(ctx, "UPDATE mcp_oauth SET data=NULL,credential_ref=? WHERE server_id=? AND target=? AND CAST(data AS BLOB)=?", ref, id, target, data)
	} else {
		meta.Ref = ref
		safe, marshalErr := json.Marshal(meta)
		if marshalErr != nil {
			return marshalErr
		}
		result, err = tx.ExecContext(ctx, "UPDATE mcp_servers SET data=? WHERE id=? AND CAST(data AS BLOB)=?", safe, id, data)
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if err := adoptCredential(ctx, tx, ref); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mcp_scrub_pending VALUES(0)"); err != nil {
		return err
	}
	return tx.Commit()
}

// secure_delete covers current mutations. Rebuild once to discard remnants
// from older releases, then truncate the WAL after every migration batch.
func (s *Store) scrubMCPCredentials(ctx context.Context) error {
	var vacuum sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT max(vacuum) FROM mcp_scrub_pending").Scan(&vacuum); err != nil || !vacuum.Valid {
		return err
	}
	if vacuum.Int64 != 0 {
		if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
			return err
		}
	}
	var busy, frames, copied int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("MCP storage checkpoint busy")
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM mcp_scrub_pending")
	return err
}
