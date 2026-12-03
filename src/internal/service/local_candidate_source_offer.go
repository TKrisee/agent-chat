package service

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const candidateSourceUnavailable = "The recorded local source export is unavailable. Do not select work that needs it."

// Keep this view separate from worker access. Root and the isolated PO see
// verified custody, never the canonical checkout or managed staging path.
func (s *Service) localCandidateSourceOffer(tx *sql.Tx, in localCandidateIntent) (string, error) {
	if in.sourceExport == "" {
		return "This request did not select a local source export.", nil
	}
	info, err := os.Lstat(in.sourceExport)
	if err != nil || !info.IsDir() || filepath.Base(in.sourceExport) != "source" || !fullCandidateRevision.MatchString(in.sourceRevision) {
		return candidateSourceUnavailable, nil
	}
	var digest string
	var bytes int64
	var count int
	var released bool
	err = tx.QueryRow(`SELECT digest,total_bytes,file_count,released FROM local_candidate_source_manifests
  WHERE origin_id=? AND source_export=?`, in.origin, in.sourceExport).Scan(&digest, &bytes, &count, &released)
	holder := filepath.Dir(in.sourceExport)
	if errors.Is(err, sql.ErrNoRows) {
		if strings.HasPrefix(filepath.Base(holder), candidateHydratedPrefix) {
			return candidateSourceUnavailable, nil
		}
		return fmt.Sprintf("Local committed source is reserved for the selected worker at base revision %s. This export does not hydrate LFS or submodules. Root and the project owner do not need file access to route it.", in.sourceRevision), nil
	}
	if err != nil {
		return "", err
	}
	if released || !s.managedHydratedHolder(holder) {
		return candidateSourceUnavailable, nil
	}
	paths, modules, ok := candidateManifestOffer(holder, in.sourceRevision, digest)
	if !ok {
		return candidateSourceUnavailable, nil
	}
	facts := fmt.Sprintf("Hydrated local source verified and reserved for the selected worker. Base revision: %s. Files: %d. Bytes: %d. Manifest SHA-256: %s. Source paths: %s.",
		in.sourceRevision, count, bytes, digest, strings.Join(paths, ", "))
	if len(modules) > 0 {
		facts += " Materialized submodule: " + strings.Join(modules, ", ") + "."
	}
	return facts + " Root and the project owner see this custody summary only. The assigned worker receives the read-only export. Do not defer because a staging path is hidden.", nil
}

// Hash the bounded app-authored manifest and parse only its header. The
// multi-gigabyte source itself is neither opened nor copied in this turn.
func candidateManifestOffer(holder, revision, wantDigest string) (paths, modules []string, ok bool) {
	root, err := os.OpenRoot(holder)
	if err != nil {
		return nil, nil, false
	}
	defer root.Close()
	f, err := root.OpenFile("manifest.tsv", attachmentOpenFlags, 0)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	const manifestLimit = 128 << 20
	if err != nil || !info.Mode().IsRegular() || info.Size() > manifestLimit {
		return nil, nil, false
	}
	digest := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(io.LimitReader(f, manifestLimit+1), digest))
	if !scanner.Scan() || scanner.Text() != "candidate-source-v1" || !scanner.Scan() || scanner.Text() != "commit\t"+revision {
		return nil, nil, false
	}
	files := false
	for scanner.Scan() {
		if files {
			continue
		}
		line := scanner.Text()
		kind, value, found := strings.Cut(line, "\t")
		if !found {
			return nil, nil, false
		}
		switch kind {
		case "file":
			files = true
		case "selection":
			selected, err := strconv.Unquote(value)
			if err != nil || !candidateSourcePath(selected) || len(paths) >= 24 {
				return nil, nil, false
			}
			paths = append(paths, snapshotQuote(selected, 512))
		case "module":
			quoted, commit, found := strings.Cut(value, "\t")
			module, err := strconv.Unquote(quoted)
			if !found || err != nil || !candidateSourcePath(module) || !fullCandidateRevision.MatchString(commit) || len(modules) >= 4 {
				return nil, nil, false
			}
			modules = append(modules, snapshotQuote(module, 512)+" at "+commit)
		default:
			return nil, nil, false
		}
	}
	return paths, modules, files && scanner.Err() == nil && hex.EncodeToString(digest.Sum(nil)) == wantDigest
}

func localCandidateDeclineText(reason string) string {
	const stopped = "The project owner did not dispatch a worker for this local assignment."
	if reason = strings.TrimSpace(reason); reason != "" {
		return stopped + "\n\n" + reason
	}
	return stopped
}
