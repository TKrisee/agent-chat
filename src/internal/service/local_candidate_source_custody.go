package service

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const candidateHydratedPrefix = "local-candidate-hydrated-"
const candidateHydratedMarker = "Agent Chat managed hydrated candidate source\n"
const candidateHydratedLimit = 8 << 30

type candidateSourceAudit struct {
	file   *os.File
	out    *bufio.Writer
	digest hash.Hash
	prefix string
	count  int
	bytes  int64
}

func beginCandidateSourceAudit(holder string, input localCandidateSource) (*candidateSourceAudit, error) {
	if err := os.WriteFile(filepath.Join(holder, "owner"), []byte(candidateHydratedMarker), 0400); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(holder, "manifest.tsv"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return nil, err
	}
	digest := sha256.New()
	audit := &candidateSourceAudit{file: file, digest: digest, out: bufio.NewWriter(io.MultiWriter(file, digest))}
	if _, err = fmt.Fprintf(audit.out, "candidate-source-v1\ncommit\t%s\n", input.Revision); err == nil {
		for _, path := range input.Paths {
			if _, err = fmt.Fprintf(audit.out, "selection\t%s\n", strconv.Quote(path)); err != nil {
				break
			}
		}
	}
	if err == nil {
		for _, module := range input.Submodules {
			if _, err = fmt.Fprintf(audit.out, "module\t%s\t%s\n", strconv.Quote(module.Path), module.Revision); err != nil {
				break
			}
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return audit, nil
}

func (a *candidateSourceAudit) record(name, blob, sha256 string, size int64) error {
	if a.prefix != "" {
		name = a.prefix + "/" + name
	}
	if _, err := fmt.Fprintf(a.out, "file\t%s\t%s\t%s\t%d\n", strconv.Quote(name), blob, sha256, size); err != nil {
		return err
	}
	a.count++
	a.bytes += size
	return nil
}

func (a *candidateSourceAudit) finish(holder string) error {
	if err := a.out.Flush(); err != nil {
		return err
	}
	if err := a.file.Sync(); err != nil {
		return err
	}
	summary := fmt.Sprintf("%s %d %d\n", hex.EncodeToString(a.digest.Sum(nil)), a.bytes, a.count)
	return os.WriteFile(filepath.Join(holder, "manifest.summary"), []byte(summary), 0400)
}

func storeCandidateSourceManifest(tx *sql.Tx, id, exported string) error {
	summary, err := os.ReadFile(filepath.Join(filepath.Dir(exported), "manifest.summary"))
	if err != nil {
		return err
	}
	var digest string
	var bytes int64
	var count int
	if n, err := fmt.Sscan(string(summary), &digest, &bytes, &count); err != nil || n != 3 || len(digest) != 64 || bytes < 0 || count == 0 {
		return errors.New("invalid hydrated source manifest summary")
	}
	_, err = tx.Exec(`INSERT INTO local_candidate_source_manifests(origin_id,source_export,digest,total_bytes,file_count)
		VALUES(?,?,?,?,?)`, id, exported, digest, bytes, count)
	return err
}

// Scope removal to the named exporter, even when recovering after a crash.
func (s *Service) managedHydratedHolder(holder string) bool {
	return s.managedSourceHolder(holder, candidateHydratedPrefix)
}

func (s *Service) managedSourceHolder(holder, prefix string) bool {
	root, err := filepath.EvalSymlinks(s.dir)
	if err != nil || filepath.Dir(holder) != root || !strings.HasPrefix(filepath.Base(holder), prefix) {
		return false
	}
	actual, err := filepath.EvalSymlinks(holder)
	if err != nil || actual != holder {
		return false
	}
	marker := filepath.Join(holder, "owner")
	st, err := os.Lstat(marker)
	if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(candidateHydratedMarker)) {
		return false
	}
	data, err := os.ReadFile(marker)
	return err == nil && string(data) == candidateHydratedMarker
}

func (s *Service) cleanupCandidateSourceOrphans() error {
	if !s.candidateSourceMu.TryLock() {
		return nil
	}
	defer s.candidateSourceMu.Unlock()
	root, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return err
	}
	items, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range items {
		holder := filepath.Join(root, entry.Name())
		if !entry.IsDir() {
			continue
		}
		if s.managedSourceHolder(holder, standingBacklogSourcePrefix) {
			var retained bool
			if err = s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM standing_backlog_sources WHERE source_root=?)", filepath.Join(holder, "source")).Scan(&retained); err != nil {
				return err
			}
			if !retained {
				if err = discardStandingSource(holder); err != nil {
					return err
				}
			}
			continue
		}
		if !s.managedHydratedHolder(holder) {
			continue
		}
		var retained bool
		if err = s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM local_candidate_source_manifests WHERE source_export=?)",
			filepath.Join(holder, "source")).Scan(&retained); err != nil {
			return err
		}
		if !retained {
			if err = discardLocalCandidateExport(filepath.Join(holder, "source")); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) cleanupOneCandidateSource() error {
	if !s.candidateSourceMu.TryLock() {
		return nil
	}
	defer s.candidateSourceMu.Unlock()
	return s.cleanupOneCandidateSourceLocked()
}

func (s *Service) cleanupOneCandidateSourceLocked() error {
	var origin, export string
	err := s.db.QueryRow(`SELECT grant.origin_id,m.source_export FROM local_candidate_source_manifests m
		JOIN local_candidate_intents grant ON grant.origin_id=m.origin_id AND grant.source_export=m.source_export
		JOIN jobs relay ON relay.id=grant.root_job_id
		LEFT JOIN jobs assignment ON assignment.id=grant.assignment_job_id
		LEFT JOIN tasks parent ON parent.id=assignment.task_id
		LEFT JOIN jobs work ON work.id=grant.worker_job_id
		WHERE m.released=0 AND NOT EXISTS(SELECT 1 FROM supplemental_reoffers reoffer
      JOIN local_candidate_issue_rows row ON row.row_key=reoffer.row_key AND row.origin_id=grant.origin_id
      JOIN jobs active ON active.id=reoffer.assignment_job_id AND active.status IN ('pending','submitted','running','uncertain')) AND (
			(relay.status='completed' AND grant.assignment_job_id IS NULL AND grant.worker_job_id IS NULL)
			OR (assignment.status='completed' AND COALESCE(assignment.diagnostic,'')='' AND assignment.result IS NOT NULL
				AND grant.worker_job_id IS NULL AND NOT EXISTS(SELECT 1 FROM local_candidate_batch_grants batch WHERE batch.origin_id=grant.origin_id)
				AND NOT EXISTS(SELECT 1 FROM po_work_items child WHERE child.parent_task_id=assignment.task_id)
				AND NOT EXISTS(SELECT 1 FROM jobs active
				 WHERE active.task_id=assignment.task_id AND active.status IN ('pending','submitted','running','uncertain')))

			OR (parent.status='completed' AND assignment.status='completed' AND work.status='completed'
				AND EXISTS(SELECT 1 FROM accepted_task_reports accepted WHERE accepted.task_id=parent.id)
				AND NOT EXISTS(SELECT 1 FROM jobs active
				 WHERE active.task_id=work.task_id AND active.status IN ('pending','submitted','running','uncertain')))
			OR (assignment.status='completed' AND COALESCE(assignment.diagnostic,'')='' AND EXISTS(
				 SELECT 1 FROM local_candidate_batch_grants batch WHERE batch.origin_id=grant.origin_id)
				AND NOT EXISTS(SELECT 1 FROM local_candidate_issue_rows row
				    LEFT JOIN jobs leaf ON leaf.id=row.worker_job_id
					WHERE row.origin_id=grant.origin_id AND (row.disposition='offered'
					 OR (row.disposition IN ('assigned','reviewed') AND (row.published_id IS NULL OR leaf.status<>'completed'
					 OR EXISTS(SELECT 1 FROM jobs pending WHERE pending.task_id=leaf.task_id AND pending.kind<>'project_report'
						AND pending.status IN ('pending','submitted','running','uncertain'))))))))
		ORDER BY m.rowid LIMIT 1`).Scan(&origin, &export)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if filepath.Base(export) != "source" || !s.managedHydratedHolder(filepath.Dir(export)) {
		return errors.New("hydrated candidate release path lost its managed ownership marker")
	}
	if st, err := os.Lstat(export); err == nil {
		if !st.IsDir() {
			return errors.New("retained candidate source is no longer a directory")
		}
		if err = setCandidateSourceDirectoryMode(export, 0700); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.RemoveAll(export); err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE local_candidate_source_manifests SET released=1 WHERE origin_id=?", origin)
	return err
}
