package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const maxBrowserSessions = 16

func (s *Store) SaveBrowserSession(ctx context.Context, verifier [32]byte, expires time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM browser_session WHERE expires<=?", time.Now().Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO browser_session(verifier,expires) VALUES(?,?)", verifier[:], expires.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM browser_session WHERE rowid IN (SELECT rowid FROM browser_session ORDER BY rowid DESC LIMIT -1 OFFSET ?)`, maxBrowserSessions); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) BrowserSessionMatches(ctx context.Context, verifier [32]byte, now time.Time) (bool, error) {
	var matched int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM browser_session WHERE verifier=? AND expires>?", verifier[:], now.Unix()).Scan(&matched)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && matched == 1, err
}
