package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/TKrisee/agent-chat/internal/credential"
	_ "github.com/mattn/go-sqlite3"
)

const schemaVersion = 17

const initialMigration = `
CREATE TABLE projects (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	initials TEXT NOT NULL,
	color INTEGER NOT NULL,
	folder TEXT NOT NULL UNIQUE,
	owner_id TEXT NOT NULL
);
CREATE TABLE channels (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('shop','project')),
	project_id TEXT REFERENCES projects(id),
	title TEXT NOT NULL
);
CREATE TABLE events (
	seq INTEGER PRIMARY KEY,
	channel_id TEXT NOT NULL REFERENCES channels(id),
	principal TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE messages (
	id TEXT PRIMARY KEY,
	seq INTEGER NOT NULL UNIQUE REFERENCES events(seq),
	channel_id TEXT NOT NULL REFERENCES channels(id),
	client_id TEXT,
	author_kind TEXT NOT NULL,
	author_id TEXT NOT NULL,
	author_name TEXT NOT NULL,
	requester_id TEXT NOT NULL,
	created_at TEXT NOT NULL,
	kind TEXT NOT NULL,
	body TEXT NOT NULL,
	reply_to TEXT REFERENCES messages(id),
	ping INTEGER NOT NULL,
	mention_id TEXT NOT NULL,
	UNIQUE (author_id, channel_id, client_id)
);
CREATE INDEX messages_channel_seq ON messages (channel_id,seq DESC);
CREATE TABLE read_positions (
	principal TEXT NOT NULL,
	channel_id TEXT NOT NULL REFERENCES channels(id),
	seq INTEGER NOT NULL,
	PRIMARY KEY (principal,channel_id)
);
INSERT INTO channels (id,kind,title) VALUES ('shop','shop','Shop');
PRAGMA user_version = 1;
`

const projectMigration = `
ALTER TABLE projects ADD COLUMN status TEXT NOT NULL DEFAULT 'waiting';
ALTER TABLE projects ADD COLUMN status_text TEXT NOT NULL DEFAULT 'Ready';
ALTER TABLE projects ADD COLUMN milestone_index INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN milestone_total INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN milestone_title TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN rev INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN card BLOB;
ALTER TABLE messages ADD COLUMN linked_channel_id TEXT REFERENCES channels(id);
CREATE TABLE project_origins (
	message_id TEXT PRIMARY KEY REFERENCES messages(id),
	project_id TEXT NOT NULL UNIQUE REFERENCES projects(id)
);
CREATE TABLE project_states (
	project_id TEXT PRIMARY KEY REFERENCES projects(id),
	state BLOB NOT NULL
);
CREATE TABLE handled_inputs (
	message_id TEXT PRIMARY KEY REFERENCES messages(id)
);
CREATE TABLE deliveries (
	project_id TEXT NOT NULL REFERENCES projects(id),
	commit_id TEXT NOT NULL,
	message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
	PRIMARY KEY (project_id,commit_id)
);
CREATE TABLE inbox_items (
	message_id TEXT PRIMARY KEY REFERENCES messages(id),
	principal TEXT NOT NULL,
	kind TEXT NOT NULL,
	title TEXT NOT NULL
);
PRAGMA user_version = 2;
`

const projectionMigration = `
CREATE TABLE project_projection_heads (
	project_id TEXT PRIMARY KEY REFERENCES projects(id),
	milestone INTEGER NOT NULL,
	revision INTEGER NOT NULL
);
CREATE TABLE project_milestones (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id),
	number INTEGER NOT NULL,
	data BLOB NOT NULL,
	UNIQUE(project_id,number)
);
CREATE TABLE project_parts (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id),
	milestone INTEGER NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE project_members (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id),
	data BLOB NOT NULL
);
ALTER TABLE channels ADD COLUMN part_id TEXT REFERENCES project_parts(id);
ALTER TABLE messages ADD COLUMN author_provider TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN author_model TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX one_thread_per_part ON channels(part_id) WHERE part_id IS NOT NULL;
CREATE TABLE part_checks (
	part_id TEXT NOT NULL REFERENCES project_parts(id),
	receipt_id TEXT NOT NULL,
	message_id TEXT NOT NULL REFERENCES messages(id),
	PRIMARY KEY(part_id,receipt_id)
);
PRAGMA user_version = 3;
`

type Store struct {
	vault      *credential.Vault
	mcpMu      sync.Mutex
	activity   liveActivity
	db         *sql.DB
	changesMu  sync.Mutex
	changes    chan struct{}
	inputFence chan struct{}
}

func Open(path string) (*Store, error) {
	return OpenWithVault(path, nil)
}

func OpenWithVault(path string, vault *credential.Vault) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalid
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: absolute, RawQuery: "_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000&_secure_delete=on"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	// The local app has one database owner. Serialize its short transactions so
	// concurrent callers cannot interleave a snapshot and a write.
	db.SetMaxOpenConns(1)
	st := &Store{db: db, vault: vault, changes: make(chan struct{}), inputFence: make(chan struct{}, 1)}
	if err := st.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("open store: %w", err)
	}
	if err := st.prepareMCPCredentials(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare MCP storage: %w", err)
	}
	return st, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// EventsChanged closes after the next local commit that can add events. Readers
// capture it before replaying the durable sequence so they cannot miss a wake.
func (s *Store) EventsChanged() <-chan struct{} {
	s.changesMu.Lock()
	defer s.changesMu.Unlock()
	return s.changes
}

func (s *Store) commitEvents(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changesMu.Lock()
	defer s.changesMu.Unlock()
	close(s.changes)
	s.changes = make(chan struct{})
	return nil
}

const interactionMigration = `
ALTER TABLE read_positions ADD COLUMN unread_anchor INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN interaction BLOB;
ALTER TABLE messages ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN edited_at TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN consumed_before INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN routed_part TEXT NOT NULL DEFAULT '';
CREATE TABLE message_reactions (
	message_id TEXT NOT NULL REFERENCES messages(id),
	principal TEXT NOT NULL,
	emoji TEXT NOT NULL,
	PRIMARY KEY(message_id,principal,emoji)
);

ALTER TABLE inbox_items ADD COLUMN opened INTEGER NOT NULL DEFAULT 0;
ALTER TABLE inbox_items ADD COLUMN resolved INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN model_overrides BLOB;
CREATE TABLE attachments (
	id TEXT PRIMARY KEY, channel_id TEXT NOT NULL REFERENCES channels(id), principal TEXT NOT NULL,
	name TEXT NOT NULL, mime TEXT NOT NULL, kind TEXT NOT NULL, size INTEGER NOT NULL, data BLOB NOT NULL,
	message_id TEXT REFERENCES messages(id), position INTEGER
);
CREATE INDEX attachments_message ON attachments(message_id,position);
CREATE TABLE skill_sources (
	id TEXT PRIMARY KEY, url TEXT NOT NULL UNIQUE, data BLOB NOT NULL
);
CREATE TABLE skill_library (
	id TEXT PRIMARY KEY, state TEXT NOT NULL, data BLOB NOT NULL
);
CREATE TABLE skill_versions (
	skill_id TEXT NOT NULL REFERENCES skill_library(id), version TEXT NOT NULL, archive BLOB NOT NULL,
	PRIMARY KEY(skill_id,version)
);
CREATE TABLE operator_settings (principal TEXT PRIMARY KEY, data BLOB NOT NULL);
PRAGMA user_version=4;
`

const skillUseMigration = `
CREATE TABLE skill_uses (
	skill_id TEXT NOT NULL, version TEXT NOT NULL, attempt TEXT NOT NULL,
	PRIMARY KEY(skill_id,version,attempt),
	FOREIGN KEY(skill_id,version) REFERENCES skill_versions(skill_id,version)
);
PRAGMA user_version=5;
`

const skillUseEvidenceMigration = `
ALTER TABLE skill_uses ADD COLUMN first_try_pass INTEGER;
ALTER TABLE skill_uses ADD COLUMN observed_files BLOB;
PRAGMA user_version=6;
`

const messageDetailMigration = `
ALTER TABLE messages ADD COLUMN detail TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN detail TEXT NOT NULL DEFAULT '';
PRAGMA user_version=7;
`

const launchMigration = `
CREATE TABLE delivery_launches (
	message_id TEXT PRIMARY KEY REFERENCES messages(id),
	spec BLOB NOT NULL
);
PRAGMA user_version=8;
`

const costProfileMigration = `
ALTER TABLE projects ADD COLUMN cost_profile TEXT NOT NULL DEFAULT '';
PRAGMA user_version=9;
`

const browserSessionMigration = `
CREATE TABLE browser_session (
	verifier BLOB NOT NULL UNIQUE CHECK(length(verifier)=32),
	expires INTEGER NOT NULL
);
PRAGMA user_version=10;
`

const registryMigration = `
ALTER TABLE skill_sources RENAME TO skill_sources_legacy;
CREATE TABLE skill_sources (
 id TEXT PRIMARY KEY, url TEXT NOT NULL, data BLOB NOT NULL,
 ref_kind TEXT NOT NULL DEFAULT '', ref TEXT NOT NULL DEFAULT '', folder TEXT NOT NULL DEFAULT '',
 UNIQUE(url,ref_kind,ref,folder)
);
INSERT INTO skill_sources(id,url,data) SELECT id,url,data FROM skill_sources_legacy;
DROP TABLE skill_sources_legacy;
CREATE TABLE mcp_servers (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, data BLOB NOT NULL, revision TEXT NOT NULL);
CREATE TABLE project_mcp (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
 lead BOOLEAN NOT NULL, worker BOOLEAN NOT NULL, PRIMARY KEY(project_id,server_id)
);
CREATE INDEX project_mcp_server ON project_mcp(server_id);
PRAGMA user_version=11;
`

const profileOnlyMigration = `
ALTER TABLE projects DROP COLUMN model_overrides;
UPDATE operator_settings SET data=json_remove(CAST(data AS TEXT),'$.roles')
 WHERE json_type(CAST(data AS TEXT),'$.roles') IS NOT NULL;
UPDATE events SET data=json_remove(CAST(data AS TEXT),'$.roles')
 WHERE type='settings.updated' AND json_type(CAST(data AS TEXT),'$.roles') IS NOT NULL;
UPDATE events SET data=json_remove(CAST(data AS TEXT),'$.modelOverrides')
 WHERE type='project.updated' AND json_type(CAST(data AS TEXT),'$.modelOverrides') IS NOT NULL;
PRAGMA user_version=13;
`

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		if _, err := tx.ExecContext(ctx, initialMigration); err != nil {
			return err
		}
		fallthrough
	case 1:
		if _, err := tx.ExecContext(ctx, projectMigration); err != nil {
			return err
		}
		fallthrough
	case 2:
		if _, err := tx.ExecContext(ctx, projectionMigration); err != nil {
			return err
		}
		fallthrough
	case 3:
		if _, err := tx.ExecContext(ctx, interactionMigration); err != nil {
			return err
		}
		fallthrough
	case 4:
		if _, err := tx.ExecContext(ctx, skillUseMigration); err != nil {
			return err
		}
		fallthrough
	case 5:
		if _, err := tx.ExecContext(ctx, skillUseEvidenceMigration); err != nil {
			return err
		}
		fallthrough
	case 6:
		if _, err := tx.ExecContext(ctx, messageDetailMigration); err != nil {
			return err
		}
		fallthrough
	case 7:
		if _, err := tx.ExecContext(ctx, launchMigration); err != nil {
			return err
		}
		fallthrough
	case 8:
		if _, err := tx.ExecContext(ctx, costProfileMigration); err != nil {
			return err
		}
		fallthrough
	case 9:
		if _, err := tx.ExecContext(ctx, browserSessionMigration); err != nil {
			return err
		}
		fallthrough
	case 10:
		if _, err := tx.ExecContext(ctx, registryMigration); err != nil {
			return err
		}
		fallthrough
	case 11:
		if _, err := tx.ExecContext(ctx, mcpOAuthMigration+"\nPRAGMA user_version=12;"); err != nil {
			return err
		}
		fallthrough
	case 12:
		if _, err := tx.ExecContext(ctx, profileOnlyMigration); err != nil {
			return err
		}
		fallthrough
	case 13:
		if _, err := tx.ExecContext(ctx, workspaceMigration); err != nil {
			return err
		}
		fallthrough
	case 14:
		if _, err := tx.ExecContext(ctx, projectFoldersMigration); err != nil {
			return err
		}
		fallthrough
	case 15:
		if _, err := tx.ExecContext(ctx, outsideChecksMigration); err != nil {
			return err
		}
		fallthrough
	case 16:
		if _, err := tx.ExecContext(ctx, mcpCredentialMigration); err != nil {
			return err
		}
	case schemaVersion:
	default:
		return fmt.Errorf("unsupported SQLite schema version %d", version)
	}
	return tx.Commit()
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface {
	Scan(...any) error
}

func currentSequence(ctx context.Context, q querier) (int64, error) {
	var seq int64
	err := q.QueryRowContext(ctx, "SELECT coalesce(max(seq), 0) FROM events").Scan(&seq)
	return seq, err
}

func (s *Store) Sequence(ctx context.Context, principal string) (int64, error) {
	if principal == "" {
		return 0, ErrInvalid
	}
	return currentSequence(ctx, s.db)
}

func (s *Store) Events(ctx context.Context, principal string, since int64, limit int) ([]Event, error) {
	if principal == "" || since < 0 || !validLimit(limit) {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT e.seq,e.type,e.data FROM events e
JOIN channels c ON c.id=e.channel_id LEFT JOIN projects p ON p.id=c.project_id
WHERE e.seq>? AND (c.kind='shop' OR p.owner_id=?) AND (e.principal='' OR e.principal=?)
ORDER BY e.seq LIMIT ?`, since, principal, principal, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := []Event{}
	for rows.Next() {
		var event Event
		var data []byte
		if err := rows.Scan(&event.Seq, &event.Type, &data); err != nil {
			return nil, err
		}
		event.Data = json.RawMessage(data)
		events = append(events, event)
	}
	return events, rows.Err()
}

func reserveEvent(ctx context.Context, tx *sql.Tx, channel, principal, kind string) (int64, error) {
	row, err := tx.ExecContext(ctx, "INSERT INTO events(channel_id,principal,type,data) VALUES(?,?,?,x'')", channel, principal, kind)
	if err != nil {
		return 0, err
	}
	return row.LastInsertId()
}

func writeEvent(ctx context.Context, tx *sql.Tx, seq int64, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE events SET data=? WHERE seq=?", data, seq)
	return err
}

func addEvent(ctx context.Context, tx *sql.Tx, channel, principal, kind string, payload any) error {
	seq, err := reserveEvent(ctx, tx, channel, principal, kind)
	if err != nil {
		return err
	}
	return writeEvent(ctx, tx, seq, payload)
}

func recordError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func validLimit(limit int) bool {
	return limit > 0 && limit <= 200
}
