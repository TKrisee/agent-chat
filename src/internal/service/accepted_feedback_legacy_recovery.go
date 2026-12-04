package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"agentchat/src/internal/runtimeapi"
)

// The .46 structured feedback schema declared reuse_workspace_job without
// requiring it. Strict providers reject that schema before returning a result.
const malformedAcceptedFeedbackSchema = "8d44dd24aac56ef7a9da570b129817f49cf0f614fcf65d99e854ac7aa248c9da"

var nativeFeedbackIntent = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Service) recoverableAcceptedFeedbackSchema(tx *sql.Tx, earlier, report string, owner agent) (bool, error) {
	prior, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", earlier))
	if err != nil {
		return false, err
	}
	if prior.Kind != runtimeapi.AcceptedReportFeedbackKind || prior.Status != "uncertain" {
		return false, nil
	}
	if err := prior.decodeRequest(); err != nil {
		return false, err
	}
	if prior.Agent != owner.ID || prior.Request.Effort != owner.Effort {
		return false, nil
	}
	current, err := s.acceptedFeedbackCurrent(tx, prior.job)
	if err != nil || !current {
		return false, err
	}

	var proven bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs failed
	 JOIN job_attempt_timing attempt ON attempt.job_id=failed.id AND attempt.ordinal=1
	 JOIN accepted_report_feedback f ON f.review_job_id=failed.id AND f.report_id=? AND f.assessment_id IS NULL
	  AND f.question_id IS NULL AND f.answer_job_id IS NULL AND f.acknowledgment_id IS NULL
	 WHERE failed.id=? AND failed.result IS NULL AND failed.status='uncertain'
	  AND failed.diagnostic='Native process exited with code 1; effects remain uncertain.'
	  AND attempt.outcome='uncertain' AND attempt.invoked_at>=attempt.claimed_at
	  AND attempt.returned_at>=attempt.invoked_at AND attempt.settled_at>=attempt.returned_at
	  AND NOT EXISTS(SELECT 1 FROM job_attempt_timing extra WHERE extra.job_id=failed.id AND extra.ordinal<>1)
	  AND NOT EXISTS(SELECT 1 FROM job_commands command WHERE command.job_id=failed.id)
	  AND NOT EXISTS(SELECT 1 FROM persistent_workspace_jobs work WHERE work.job_id=failed.id)
	  AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases reuse WHERE reuse.job_id=failed.id)
	  AND NOT EXISTS(SELECT 1 FROM accepted_report_feedback_schema_recoveries recovery WHERE recovery.report_id=f.report_id))`,
		report, earlier).Scan(&proven)
	if err != nil || !proven {
		return false, err
	}
	return s.emptyAcceptedFeedbackLegacyJournal(earlier)
}

func (s *Service) emptyAcceptedFeedbackLegacyJournal(id string) (bool, error) {
	key := sha256.Sum256([]byte(id))
	dir := filepath.Join(s.dir, "codex", hex.EncodeToString(key[:]))
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	for _, name := range []string{"complete", "retryable", "validation"} {
		_, err := os.Lstat(filepath.Join(dir, name))
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	result, err := os.Lstat(filepath.Join(dir, "result.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !result.Mode().IsRegular() || result.Size() != 0 {
		return false, err
	}
	for _, file := range []struct {
		name string
		size int64
		want func([]byte) bool
	}{
		{"intent", 64, nativeFeedbackIntent.Match},
		{"execution", 6, func(b []byte) bool { return string(b) == "exit:1" }},
		{"schema.json", 1648, func(b []byte) bool {
			h := sha256.Sum256(b)
			return hex.EncodeToString(h[:]) == malformedAcceptedFeedbackSchema
		}},
	} {
		path := filepath.Join(dir, file.name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.size {
			return false, err
		}
		b, err := os.ReadFile(path)
		if err != nil || !file.want(b) {
			return false, err
		}
	}
	return true, nil
}
