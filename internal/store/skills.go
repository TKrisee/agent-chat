package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

type SkillStatus struct {
	KeptFromOlderCommit bool     `json:"keptFromOlderCommit,omitempty"`
	Command             *bool    `json:"command,omitempty"`
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Description         string   `json:"description,omitempty"`
	SourceCommit        string   `json:"sourceCommit,omitempty"`
	External            bool     `json:"external,omitempty"`
	AdoptedAt           string   `json:"adoptedAt,omitempty"`
	FirstTrySuccesses   int      `json:"firstTrySuccesses,omitempty"`
	SourceID            string   `json:"sourceId,omitempty"`
	SourceLabel         string   `json:"sourceLabel"`
	State               string   `json:"state"`
	Uses                int      `json:"uses"`
	FirstTryPassRate    *float64 `json:"firstTryPassRate,omitempty"`
	ObservedFiles       []string `json:"observedFiles"`
	Version             string   `json:"version,omitempty"`
}

type SkillSkip struct {
	Folder string `json:"folder"`
	Reason string `json:"reason"`
}

type SkillSource struct {
	Ref           string            `json:"ref,omitempty"`
	RefKind       string            `json:"refKind,omitempty"`
	Folder        string            `json:"folder,omitempty"`
	FetchedCommit string            `json:"fetchedCommit,omitempty"`
	ImportedCount int               `json:"importedCount"`
	Skipped       []SkillSkip       `json:"skipped"`
	Members       map[string]string `json:"members,omitempty"`

	ID            string `json:"id"`
	URL           string `json:"url"`
	Label         string `json:"label"`
	Commit        string `json:"commit,omitempty"`
	RefreshedAt   string `json:"refreshedAt,omitempty"`
	LastAttemptAt string `json:"lastAttemptAt,omitempty"`
	State         string `json:"state"`
	Note          string `json:"note,omitempty"`
}

func (s SkillSource) Includes(item SkillStatus) bool {
	if s.ID != item.SourceID {
		return false
	}
	if s.Members == nil {
		return s.Commit != "" && s.Commit == item.SourceCommit
	}
	_, present := s.Members[item.ID]
	return present
}

type LocalSkill struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	SourceLabel string `json:"sourceLabel"`
	Imported    bool   `json:"imported"`
}

type SkillLibrary struct {
	Skills       []SkillStatus `json:"skills"`
	Sources      []SkillSource `json:"sources"`
	LocalImports []LocalSkill  `json:"localImports"`
}

func (s *Store) Skills(ctx context.Context) (SkillLibrary, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SkillLibrary{}, err
	}
	defer tx.Rollback()
	skills, err := skillRecords[SkillStatus](ctx, tx, "SELECT data FROM skill_library ORDER BY id")
	if err != nil {
		return SkillLibrary{}, err
	}
	sources, err := skillRecords[SkillSource](ctx, tx, "SELECT data FROM skill_sources ORDER BY id")
	if err != nil {
		return SkillLibrary{}, err
	}
	return SkillLibrary{Skills: skills, Sources: sources, LocalImports: []LocalSkill{}}, tx.Commit()
}

func skillRecords[T any](ctx context.Context, tx *sql.Tx, query string) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := []T{}
	for rows.Next() {
		item, err := readRecord[T](rows)
		if err != nil {
			return nil, err
		}
		results = append(results, item)
	}
	return results, rows.Err()
}

func validSkillState(state string) bool {
	return state == "active" || state == "provisional" || state == "archived"
}

func (s *Store) AddSkillSource(ctx context.Context, raw string) (SkillSource, error) {
	return s.AddScopedSkillSource(ctx, raw, "", "", "")
}

func (s *Store) AddScopedSkillSource(ctx context.Context, raw, ref, refKind, folder string) (SkillSource, error) {
	raw = strings.TrimSpace(raw)
	target, err := ParseSkillSourceURL(raw)
	if err != nil {
		return SkillSource{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SkillSource{}, err
	}
	defer tx.Rollback()
	source, err := readRecord[SkillSource](tx.QueryRowContext(ctx, "SELECT data FROM skill_sources WHERE url=? AND ref_kind=? AND ref=? AND folder=?", raw, refKind, ref, folder))
	if err == nil {
		return source, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return SkillSource{}, err
	}
	source = SkillSource{ID: "source-" + rand.Text(), URL: raw, Label: target.Hostname() + target.Path, State: "pending", Ref: ref, RefKind: refKind, Folder: folder, Skipped: []SkillSkip{}}
	encoded, err := json.Marshal(source)
	if err != nil {
		return SkillSource{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO skill_sources(id,url,ref_kind,ref,folder,data) VALUES(?,?,?,?,?,?)", source.ID, source.URL, refKind, ref, folder, encoded); err != nil {
		return SkillSource{}, err
	}
	return source, tx.Commit()
}

func ParseSkillSourceURL(raw string) (*url.URL, error) {
	target, err := url.Parse(raw)
	if err != nil || len(raw) > 1024 || !validSkillSource(target) ||
		target.Path == "" || target.RawQuery != "" || target.Fragment != "" || target.ForceQuery {
		return nil, ErrInvalid
	}
	return target, nil
}

func validSkillSource(target *url.URL) bool {
	if target == nil || target.Hostname() == "" {
		return false
	}
	if target.Scheme == "https" {
		return target.User == nil
	}
	if target.Scheme != "ssh" {
		return false
	}
	if target.User == nil {
		return true
	}
	_, password := target.User.Password()
	return !password && target.User.Username() == "git"
}

func (s *Store) SkillSource(ctx context.Context, id string) (SkillSource, error) {
	return readRecord[SkillSource](s.db.QueryRowContext(ctx, "SELECT data FROM skill_sources WHERE id=?", id))
}

func (s *Store) RecordSkillSource(ctx context.Context, source SkillSource) error {
	return recordSkillSource(ctx, s.db, source)
}

type skillExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func recordSkillSource(ctx context.Context, db skillExecer, source SkillSource) error {
	if source.State != "pending" && source.State != "ready" && source.State != "failed" {
		return ErrInvalid
	}
	if source.State == "ready" && (source.Commit == "" || source.RefreshedAt == "") {
		return ErrInvalid
	}
	data, err := json.Marshal(source)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, "UPDATE skill_sources SET data=? WHERE id=? AND url=?", data, source.ID, source.URL)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) SaveSkillVersion(ctx context.Context, item SkillStatus, archive []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveSkillVersion(ctx, tx, item, archive); err != nil {
		return err
	}
	return tx.Commit()
}

type SkillVersionInput struct {
	Item    SkillStatus
	Archive []byte
}

func (s *Store) CommitSkillSourceVersion(ctx context.Context, source SkillSource, versions []SkillVersionInput) error {
	if source.State != "ready" || len(versions) == 0 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, version := range versions {
		if version.Item.SourceID != source.ID || version.Item.SourceCommit != source.Commit {
			return ErrInvalid
		}
		if err := saveSkillVersion(ctx, tx, version.Item, version.Archive); err != nil {
			return err
		}
	}
	if err := recordSkillSource(ctx, tx, source); err != nil {
		return err
	}
	return tx.Commit()
}

func saveSkillVersion(ctx context.Context, tx *sql.Tx, item SkillStatus, archive []byte) error {
	if item.ID == "" || strings.TrimSpace(item.Name) == "" || item.Version == "" || !validSkillState(item.State) ||
		len(archive) == 0 || len(archive) > MaxAttachmentBytes {
		return ErrInvalid
	}
	if item.ObservedFiles == nil {
		item.ObservedFiles = []string{}
	}
	current, err := readRecord[SkillStatus](tx.QueryRowContext(ctx, "SELECT data FROM skill_library WHERE id=?", item.ID))
	if err == nil {
		item.State, item.Uses, item.FirstTrySuccesses = current.State, current.Uses, current.FirstTrySuccesses
		item.FirstTryPassRate, item.ObservedFiles = current.FirstTryPassRate, current.ObservedFiles
		item.External, item.AdoptedAt = current.External, current.AdoptedAt
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO skill_library(id,state,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, item.ID, item.State, data); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO skill_versions(skill_id,version,archive) VALUES(?,?,?) ON CONFLICT(skill_id,version) DO NOTHING`, item.ID, item.Version, archive)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var same bool
		if err := tx.QueryRowContext(ctx, "SELECT archive=? FROM skill_versions WHERE skill_id=? AND version=?", archive, item.ID, item.Version).Scan(&same); err != nil {
			return err
		}
		if !same {
			return ErrInvalid
		}
	}
	return nil
}

func (s *Store) SetSkillState(ctx context.Context, id, state string) (SkillStatus, error) {
	if !validSkillState(state) {
		return SkillStatus{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SkillStatus{}, err
	}
	defer tx.Rollback()
	item, err := readRecord[SkillStatus](tx.QueryRowContext(ctx, "SELECT data FROM skill_library WHERE id=?", id))
	if err != nil {
		return SkillStatus{}, err
	}
	item.State = state
	data, err := json.Marshal(item)
	if err != nil {
		return SkillStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE skill_library SET state=?,data=? WHERE id=?", state, data, id); err != nil {
		return SkillStatus{}, err
	}
	return item, tx.Commit()
}

func (s *Store) ExportSkill(ctx context.Context, id string) (SkillStatus, []byte, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SkillStatus{}, nil, err
	}
	defer tx.Rollback()
	item, err := readRecord[SkillStatus](tx.QueryRowContext(ctx, "SELECT data FROM skill_library WHERE id=?", id))
	if err != nil {
		return SkillStatus{}, nil, err
	}
	var archive []byte
	err = tx.QueryRowContext(ctx, "SELECT archive FROM skill_versions WHERE skill_id=? AND version=?", id, item.Version).Scan(&archive)
	if err != nil {
		return SkillStatus{}, nil, recordError(err)
	}
	return item, archive, tx.Commit()
}

func (s *Store) RecordSkillUse(ctx context.Context, id, version, attempt string, passed bool, observed []string) error {
	if id == "" || version == "" || attempt == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	item, err := readRecord[SkillStatus](tx.QueryRowContext(ctx, "SELECT data FROM skill_library WHERE id=?", id))
	if err != nil {
		return err
	}
	var observations []byte
	if observed != nil {
		observations, err = json.Marshal(observed)
		if err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO skill_uses(skill_id,version,attempt,first_try_pass,observed_files)
SELECT skill_id,version,?,?,? FROM skill_versions WHERE skill_id=? AND version=?`, attempt, passed, observations, id, version)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return tx.Commit()
	}
	item.Uses++
	if passed {
		item.FirstTrySuccesses++
	}
	if passed && len(observed) > 0 && item.State == "provisional" && item.Version == version {
		item.State = "active"
	}
	rate := float64(item.FirstTrySuccesses) / float64(item.Uses)
	item.FirstTryPassRate = &rate
	seen := map[string]bool{}
	for _, name := range item.ObservedFiles {
		seen[name] = true
	}
	for _, name := range observed {
		if !seen[name] && len(item.ObservedFiles) < 100 {
			seen[name] = true
			item.ObservedFiles = append(item.ObservedFiles, name)
		}
	}
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE skill_library SET data=?,state=? WHERE id=?", data, item.State, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SkillVersion(ctx context.Context, id, version string) ([]byte, error) {
	var archive []byte
	err := s.db.QueryRowContext(ctx, "SELECT archive FROM skill_versions WHERE skill_id=? AND version=?", id, version).Scan(&archive)
	return archive, recordError(err)
}

func (s *Store) AdoptSkill(ctx context.Context, id, version string) (SkillStatus, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SkillStatus{}, err
	}
	defer tx.Rollback()
	item, err := readRecord[SkillStatus](tx.QueryRowContext(ctx, "SELECT data FROM skill_library WHERE id=?", id))
	if err != nil {
		return SkillStatus{}, err
	}
	if item.Version != version || item.State == "archived" {
		return SkillStatus{}, ErrInvalid
	}
	if !item.External {
		return item, tx.Commit()
	}
	source, err := readRecord[SkillSource](tx.QueryRowContext(ctx, "SELECT data FROM skill_sources WHERE id=?", item.SourceID))
	if err != nil {
		return SkillStatus{}, err
	}
	if !source.Includes(item) {
		return SkillStatus{}, ErrNotFound
	}
	item.External = false
	item.AdoptedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.Marshal(item)
	if err != nil {
		return SkillStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE skill_library SET data=? WHERE id=?", data, id); err != nil {
		return SkillStatus{}, err
	}
	return item, tx.Commit()
}
