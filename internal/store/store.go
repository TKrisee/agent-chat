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

	"github.com/TKrisee/slop-machine/internal/credential"
	_ "github.com/mattn/go-sqlite3"
)

const schemaVersion = 28

// schema creates the database. The app opens only a database at
// schemaVersion: it reads nothing an earlier version wrote.
const schema = `
CREATE TABLE projects (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	initials TEXT NOT NULL,
	color INTEGER NOT NULL,
	folder TEXT NOT NULL UNIQUE
, status TEXT NOT NULL DEFAULT 'waiting', status_text TEXT NOT NULL DEFAULT 'Ready', milestone_index INTEGER NOT NULL DEFAULT 0, milestone_total INTEGER NOT NULL DEFAULT 0, milestone_title TEXT NOT NULL DEFAULT '', rev INTEGER NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', cost_profile TEXT NOT NULL DEFAULT '', use_home_folder BOOLEAN NOT NULL DEFAULT 0, warm_folders BLOB, checks_outside_sandbox BOOLEAN NOT NULL DEFAULT 0, push TEXT NOT NULL DEFAULT 'inherit');
CREATE TABLE channels (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('shop','project')),
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	title TEXT NOT NULL
, part_id TEXT REFERENCES project_parts(id) ON DELETE CASCADE);
CREATE TABLE events (
	seq INTEGER PRIMARY KEY,
	channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
	type TEXT NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE messages (
	id TEXT PRIMARY KEY,
	seq INTEGER NOT NULL UNIQUE REFERENCES events(seq),
	channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
	client_id TEXT,
	author_kind TEXT NOT NULL,
	author_id TEXT NOT NULL,
	author_name TEXT NOT NULL,
	created_at TEXT NOT NULL,
	kind TEXT NOT NULL,
	body TEXT NOT NULL,
	reply_to TEXT REFERENCES messages(id) ON DELETE CASCADE,
	ping INTEGER NOT NULL,
	mentions_me BOOLEAN NOT NULL, card BLOB, linked_channel_id TEXT REFERENCES channels(id), author_provider TEXT NOT NULL DEFAULT '', author_model TEXT NOT NULL DEFAULT '', interaction BLOB, pinned INTEGER NOT NULL DEFAULT 0, deleted INTEGER NOT NULL DEFAULT 0, edited_at TEXT NOT NULL DEFAULT '', consumed_before INTEGER NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '',
	UNIQUE (author_id, channel_id, client_id)
);
CREATE TABLE read_positions (
	channel_id TEXT PRIMARY KEY REFERENCES channels(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL, unread_anchor INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE project_states (
	project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
	state BLOB NOT NULL
);
CREATE TABLE handled_inputs (
	message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE
);
CREATE TABLE inbox_items (
	message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
	kind TEXT NOT NULL,
	title TEXT NOT NULL
, opened INTEGER NOT NULL DEFAULT 0, resolved INTEGER NOT NULL DEFAULT 0);
CREATE TABLE project_projection_heads (
	project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
	milestone INTEGER NOT NULL,
	revision INTEGER NOT NULL
);
CREATE TABLE project_milestones (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	number INTEGER NOT NULL,
	data BLOB NOT NULL,
	UNIQUE(project_id,number)
);
CREATE TABLE project_parts (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	milestone INTEGER NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE project_members (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	data BLOB NOT NULL
);
CREATE TABLE message_reactions (
	message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	emoji TEXT NOT NULL,
	PRIMARY KEY(message_id,emoji)
);
CREATE TABLE attachments (
	id TEXT PRIMARY KEY, channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
	name TEXT NOT NULL, mime TEXT NOT NULL, kind TEXT NOT NULL, size INTEGER NOT NULL, data BLOB NOT NULL,
	message_id TEXT REFERENCES messages(id) ON DELETE CASCADE, position INTEGER
);
CREATE TABLE operator_settings (id INTEGER PRIMARY KEY CHECK(id=1), data BLOB NOT NULL);
CREATE TABLE delivery_launches (
	message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
	spec BLOB NOT NULL
);
CREATE TABLE browser_session (
	verifier BLOB NOT NULL UNIQUE CHECK(length(verifier)=32),
	expires INTEGER NOT NULL
);
CREATE TABLE mcp_servers (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, data BLOB NOT NULL, revision TEXT NOT NULL);
CREATE TABLE project_mcp (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
 lead BOOLEAN NOT NULL, worker BOOLEAN NOT NULL, PRIMARY KEY(project_id,server_id)
);
CREATE TABLE project_folders (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL,
 name TEXT NOT NULL,
 path TEXT NOT NULL UNIQUE,
 common_dir TEXT NOT NULL,
 position INTEGER NOT NULL,
 PRIMARY KEY(project_id, id),
 UNIQUE(project_id, name)
);
CREATE INDEX messages_channel_seq ON messages (channel_id,seq DESC);
CREATE UNIQUE INDEX one_thread_per_part ON channels(part_id) WHERE part_id IS NOT NULL;
CREATE INDEX attachments_message ON attachments(message_id,position);
CREATE INDEX project_mcp_server ON project_mcp(server_id);
INSERT INTO channels (id,kind,title) VALUES ('shop','shop','Shop');
PRAGMA user_version = 28;
`

type Store struct {
	vault                *credential.Vault
	mcpMu                sync.Mutex
	activity             liveActivity
	db                   *sql.DB
	changesMu            sync.Mutex
	changes              chan struct{}
	projectAccessChanges chan struct{}
}

func Open(path string, vault *credential.Vault) (*Store, error) {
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
	// The address of a file starts with a slash, also before a drive's letter.
	dsn := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(absolute), "/"), RawQuery: "_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000&_secure_delete=on"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	// The local app has one database owner. Serialize its short transactions so
	// concurrent callers cannot interleave a snapshot and a write.
	db.SetMaxOpenConns(1)
	st := &Store{db: db, vault: vault, changes: make(chan struct{}), projectAccessChanges: make(chan struct{}, 1)}
	if err := st.create(context.Background(), absolute); err != nil {
		db.Close()
		return nil, fmt.Errorf("open store: %w", err)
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

// write runs change in one transaction. Event readers wake after the commit.
func (s *Store) write(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

// writeValue is write for a change that returns a value.
func writeValue[T any](ctx context.Context, s *Store, change func(*sql.Tx) (T, error)) (T, error) {
	var value T
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		value, err = change(tx)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return value, nil
}

// readValue reads from one consistent snapshot.
func readValue[T any](ctx context.Context, s *Store, read func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	value, err := read(tx)
	if err != nil {
		return zero, err
	}
	return value, tx.Commit()
}

// create creates a new database's tables. A database at any other version
// is refused.
func (s *Store) create(ctx context.Context, path string) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case schemaVersion:
		_, err := s.db.ExecContext(ctx, rulesTable)
		return err
	case 0:
		return s.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, schema+rulesTable)
			return err
		})
	}
	return fmt.Errorf("%s is a version %d database; this Slop Machine opens only version %d: move the file away to start fresh", path, version, schemaVersion)
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface {
	Scan(...any) error
}

// queryAll scans every row of a query.
func queryAll[T any](ctx context.Context, q querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func currentSequence(ctx context.Context, q querier) (int64, error) {
	var seq int64
	err := q.QueryRowContext(ctx, "SELECT coalesce(max(seq), 0) FROM events").Scan(&seq)
	return seq, err
}

func (s *Store) Sequence(ctx context.Context) (int64, error) {
	return currentSequence(ctx, s.db)
}

func (s *Store) Events(ctx context.Context, since int64, limit int) ([]Event, error) {
	if since < 0 || !validLimit(limit) {
		return nil, ErrInvalid
	}
	return queryAll(ctx, s.db, func(row scanner) (Event, error) {
		var event Event
		var data []byte
		err := row.Scan(&event.Seq, &event.Type, &data)
		event.Data = json.RawMessage(data)
		return event, err
	}, "SELECT seq,type,data FROM events WHERE seq>? ORDER BY seq LIMIT ?", since, limit)
}

func reserveEvent(ctx context.Context, tx *sql.Tx, channel, kind string) (int64, error) {
	row, err := tx.ExecContext(ctx, "INSERT INTO events(channel_id,type,data) VALUES(?,?,x'')", channel, kind)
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

func addEvent(ctx context.Context, tx *sql.Tx, channel, kind string, payload any) error {
	seq, err := reserveEvent(ctx, tx, channel, kind)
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
