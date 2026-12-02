package service

import (
	"context"
	"database/sql"
	"log"
	"path"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

const maxCommandsPerAttempt = 256

var commandEventID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)

type jobCommand struct {
	Attempt int64  `json:"attempt"`
	Command string `json:"command"`
	CWD     string `json:"cwd,omitempty"`
	Status  string `json:"status"`
	Started *int64 `json:"started_at"`
	Ended   *int64 `json:"ended_at"`
	Exit    *int   `json:"exit_code"`
}

func safeCommandText(value string, maxBytes int) bool {
	return len(value) <= maxBytes && utf8.ValidString(value) &&
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
}

func (s *Service) observeJobCommands(ctx context.Context, jobID string, attempt int64) context.Context {
	if attempt == 0 {
		return ctx
	}
	var reportError sync.Once
	return runtimeapi.WithCommandObserver(ctx, func(event runtimeapi.CommandEvent) error {
		if err := s.recordJobCommand(jobID, attempt, event); err != nil {
			reportError.Do(func() { log.Printf("command history write failed for job %s", jobID) })
		}
		return nil
	})
}

func (s *Service) recordJobCommand(jobID string, attempt int64, event runtimeapi.CommandEvent) error {
	if !commandEventID.MatchString(event.ID) || strings.TrimSpace(event.Command) == "" || !safeCommandText(event.Command, 4096) || event.At.IsZero() {
		return nil
	}
	cwd := event.CWD
	if !safeCommandText(cwd, 1024) || strings.ContainsAny(cwd, `\:`) || path.IsAbs(cwd) ||
		cwd == ".." || strings.HasPrefix(cwd, "../") || path.Clean(cwd) != cwd {
		cwd = ""
	}
	var started, ended *int64
	observed := event.At.UnixMilli()
	exit := event.ExitCode
	switch event.Status {
	case "running":
		started, exit = &observed, nil
	case "completed", "failed", "interrupted", "unknown":
		ended = &observed
	default:
		return nil
	}
	// The attempt scope is fixed at invocation; late callbacks cannot write into a retry.
	_, err := s.db.Exec(`
		INSERT INTO job_commands(job_id,attempt_ordinal,event_id,command,cwd,status,started_at,ended_at,exit_code)
		SELECT ?,?,?,?,?,?,?,?,? FROM job_attempt_timing a
		WHERE a.job_id=? AND a.ordinal=? AND a.invoked_at IS NOT NULL AND a.returned_at IS NULL AND a.settled_at IS NULL
		  AND (EXISTS(SELECT 1 FROM job_commands WHERE job_id=a.job_id AND attempt_ordinal=a.ordinal AND event_id=?)
		       OR (SELECT count(*) FROM job_commands WHERE job_id=a.job_id AND attempt_ordinal=a.ordinal) < ?)
		ON CONFLICT(job_id,attempt_ordinal,event_id) DO UPDATE SET
		  status=excluded.status,ended_at=excluded.ended_at,exit_code=excluded.exit_code
		WHERE job_commands.ended_at IS NULL AND excluded.ended_at IS NOT NULL`,
		jobID, attempt, event.ID, event.Command, cwd, event.Status, started, ended, exit,
		jobID, attempt, event.ID, maxCommandsPerAttempt)
	return err
}

func readJobCommands(tx *sql.Tx, jobID string) ([]jobCommand, error) {
	rows, err := tx.Query(`
		SELECT c.attempt_ordinal,c.command,c.cwd,
		       CASE WHEN c.status='running' AND (a.returned_at IS NOT NULL OR a.settled_at IS NOT NULL)
		            THEN 'unknown' ELSE c.status END,
		       c.started_at,c.ended_at,c.exit_code
		FROM job_commands c JOIN job_attempt_timing a ON a.job_id=c.job_id AND a.ordinal=c.attempt_ordinal
		WHERE c.job_id=? ORDER BY c.attempt_ordinal,COALESCE(c.started_at,c.ended_at),c.rowid`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commands := []jobCommand{}
	for rows.Next() {
		var c jobCommand
		if err := rows.Scan(&c.Attempt, &c.Command, &c.CWD, &c.Status, &c.Started, &c.Ended, &c.Exit); err != nil {
			return nil, err
		}
		commands = append(commands, c)
	}
	return commands, rows.Err()
}
