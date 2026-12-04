package service

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var legacyRetainedPatchCitation = regexp.MustCompile(
	"`([0-9a-f-]{36})` from review `([0-9a-f-]{36})` matched SHA-256 `([0-9a-f]{64})`",
)

func (s *Service) retainedLegacyCheckout(tx *sql.Tx, origin retainedCheckoutOrigin, project, po string, evidence retainedCheckoutEvidence) (retainedCheckoutEvidence, error) {
	req := origin.work.Request
	if !req.LocalCandidateWork || req.LocalCandidateSourceRoot == "" || !fullCandidateRevision.MatchString(req.LocalCandidateSourceRevision) {
		return evidence, errors.New("no reviewed typed manifest or retained source export is available")
	}

	var note string
	err := tx.QueryRow(`SELECT CAST(a.content AS TEXT) FROM attachments a
	 WHERE a.message_id=? AND a.media_type='text/markdown' AND length(a.content) BETWEEN 1 AND 65536
	  AND (SELECT count(*) FROM attachments b WHERE b.message_id=a.message_id AND b.media_type='text/markdown')=1`,
		origin.receipt).Scan(&note)
	if err != nil {
		return evidence, err
	}
	if strings.Count(note, "\n```\n"+evidence.Path+"\n```\n") != 1 {
		return evidence, errors.New("the accepted worker custody receipt does not identify this precise checkout")
	}

	var digest string
	var fileCount int
	var totalSize int64
	err = tx.QueryRow(`SELECT saved.digest,saved.file_count,saved.total_bytes FROM local_candidate_source_manifests saved
	 JOIN local_candidate_intents i ON i.origin_id=saved.origin_id AND i.source_export=saved.source_export
	  AND i.source_revision=? AND i.project_id=? AND i.po_id=?
	 WHERE saved.source_export=? AND (i.worker_job_id=? OR EXISTS(SELECT 1 FROM local_candidate_issue_rows row
	  WHERE row.origin_id=i.origin_id AND row.worker_job_id=? AND row.disposition='reviewed'))`,
		req.LocalCandidateSourceRevision, project, po, req.LocalCandidateSourceRoot, origin.work.ID, origin.work.ID).
		Scan(&digest, &fileCount, &totalSize)
	if err != nil {
		return evidence, err
	}
	holder := filepath.Dir(req.LocalCandidateSourceRoot)
	if filepath.Base(req.LocalCandidateSourceRoot) != "source" || !s.managedHydratedHolder(holder) ||
		!strings.Contains(note, "`"+req.LocalCandidateSourceRevision+"`") || !strings.Contains(note, "`"+digest+"`") {
		return evidence, errors.New("the original retained source manifest is outside accepted custody")
	}
	evidence.ManifestPath = filepath.Join(holder, "manifest.tsv")
	data, err := readRetainedBaseManifest(holder, digest)
	if err != nil {
		return evidence, err
	}
	files, err := parseLegacyRetainedManifest(data, req.LocalCandidateSourceRevision, fileCount, totalSize)
	if err != nil {
		return evidence, err
	}
	citations := legacyRetainedPatchCitation.FindAllStringSubmatch(note, 2)
	if len(citations) != 1 {
		return evidence, errors.New("the legacy checkout receipt must name exactly one reviewed patch")
	}
	patch, err := readRetainedLegacyPatch(tx, project, po, origin.work.Source, citations[0][1], citations[0][2], citations[0][3])
	if err != nil {
		return evidence, err
	}
	if err := proveRetainedLegacyPostimage(evidence.Path, files, patch); err != nil {
		return evidence, err
	}
	evidence.ManifestSHA256 = retainedManifestDigest(files)
	return evidence, nil
}

func readRetainedBaseManifest(holder, digest string) ([]byte, error) {
	root, err := os.OpenRoot(holder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := openRetainedCheckoutFile(root, "manifest.tsv")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRetainedCheckoutManifest+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRetainedCheckoutManifest || retainedBytesSHA(data) != digest {
		return nil, errors.New("the original retained source manifest changed")
	}
	return data, nil
}

func readRetainedLegacyPatch(tx *sql.Tx, project, po, assignment, attachment, acceptance, digest string) ([]byte, error) {
	var patch []byte
	var receipt, review string
	err := tx.QueryRow(`SELECT original.content,checked.source_id,checked.id
	 FROM accepted_task_reports accepted JOIN jobs checked ON checked.id=accepted.job_id AND checked.status='completed'
	  AND COALESCE(checked.diagnostic,'')='' AND checked.kind='review' AND checked.agent_id=? AND checked.project_id=?
	 JOIN message_attachments linked ON linked.message_id=accepted.message_id AND linked.attachment_id=?
	 JOIN attachments original ON original.id=linked.attachment_id AND original.message_id=checked.source_id
	  AND original.media_type='text/x-diff' AND length(original.content) BETWEEN 1 AND ?
	 JOIN message_attachments provided ON provided.message_id=? AND provided.attachment_id=original.id
	 WHERE accepted.message_id=?`, po, project, attachment, maxAttachment, assignment, acceptance).
		Scan(&patch, &receipt, &review)
	if err != nil {
		return nil, err
	}
	valid, err := reviewedWorkerReferenceEligible(tx, attachment, project, po, receipt, review)
	if err != nil {
		return nil, err
	}
	if !valid || retainedBytesSHA(patch) != digest {
		return nil, errors.New("the patch is not the exact reviewed artifact from the worker assignment")
	}
	return patch, nil
}

type retainedLegacyChange struct {
	name, after string
	added       bool
}

var retainedLegacyIndex = regexp.MustCompile(`^index ([0-9a-f]{7,40})\.\.([0-9a-f]{7,40})( 100644)?$`)

func parseRetainedLegacyPatch(patch []byte) ([]retainedLegacyChange, error) {
	if !bytes.HasPrefix(patch, []byte("diff --git ")) || bytes.ContainsRune(patch, 0) {
		return nil, errors.New("legacy patch is not a plain text Git diff")
	}
	sections := strings.Split(string(patch), "\ndiff --git ")
	if len(sections) > 256 {
		return nil, errors.New("legacy patch exceeds the bounded changed-file count")
	}
	sections[0] = strings.TrimPrefix(sections[0], "diff --git ")
	seen := map[string]bool{}
	out := make([]retainedLegacyChange, 0, len(sections))
	for _, section := range sections {
		head := strings.SplitN(section, "\n", 7)
		paths := strings.Split(head[0], " ")
		if len(head) < 6 || len(paths) != 2 || !strings.HasPrefix(paths[0], "a/") {
			return nil, errors.New("invalid legacy patch file header")
		}
		name := strings.TrimPrefix(paths[0], "a/")
		if !candidateSourcePath(name) || paths[1] != "b/"+name || seen[name] {
			return nil, errors.New("legacy patch has a duplicate, renamed or unsafe path")
		}
		index := 1
		oldName := paths[0]
		added := head[index] == "new file mode 100644"
		if added {
			index++
			oldName = "/dev/null"
		}
		digests := retainedLegacyIndex.FindStringSubmatch(head[index])
		if len(digests) != 4 || (added && strings.Trim(digests[1], "0") != "") ||
			head[index+1] != "--- "+oldName || head[index+2] != "+++ "+paths[1] ||
			!strings.HasPrefix(head[index+3], "@@ ") {
			return nil, errors.New("legacy patch uses unsupported file metadata")
		}
		seen[name] = true
		out = append(out, retainedLegacyChange{name: name, after: digests[2], added: added})
	}
	return out, nil
}

// Reverse the exact authenticated diff in an isolated scratch directory. The
// original SHA-256 hashes verify all unchanged context, even when legacy Git
// diff headers contain abbreviated blob identifiers.
func proveRetainedLegacyPostimage(checkout string, files map[string]retainedFile, patch []byte) error {
	changes, err := parseRetainedLegacyPatch(patch)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	scratch, err := os.MkdirTemp("", "agentchat-retained-patch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	after := make(map[string]retainedFile, len(changes))
	for _, change := range changes {
		if _, exists := files[change.name]; exists == change.added {
			return errors.New("legacy diff adds an existing file or modifies an unknown one")
		}
		content, err := readRetainedPatchPostimage(root, change.name)
		if err != nil {
			return err
		}
		blob := sha1.New() // Git's recorded legacy object ID, not the source digest.
		fmt.Fprintf(blob, "blob %d\x00", len(content))
		_, _ = blob.Write(content)
		if !strings.HasPrefix(hex.EncodeToString(blob.Sum(nil)), change.after) {
			return fmt.Errorf("checkout file %q has the wrong reviewed patch postimage", change.name)
		}
		after[change.name] = retainedFile{hash: retainedBytesSHA(content), size: int64(len(content))}
		target := filepath.Join(scratch, filepath.FromSlash(change.name))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(target, content, 0600); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "apply", "--reverse", "--no-index", "--whitespace=nowarn", "-")
	cmd.Dir = scratch
	cmd.Stdin = bytes.NewReader(patch)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_CEILING_DIRECTORIES=" + filepath.Dir(scratch)}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("could not verify the exact inverse reviewed diff: %w", err)
	}
	for _, change := range changes {
		name := filepath.Join(scratch, filepath.FromSlash(change.name))
		if change.added {
			if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				return errors.New("the inverse patch did not remove an exact addition")
			}
		} else {
			before, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			expected := files[change.name]
			if int64(len(before)) != expected.size || retainedBytesSHA(before) != expected.hash {
				return fmt.Errorf("inverse patch file %q does not match the retained source manifest", change.name)
			}
		}
		files[change.name] = after[change.name]
	}
	return verifyRetainedCheckoutFiles(checkout, files)
}

func readRetainedPatchPostimage(root *os.Root, name string) ([]byte, error) {
	f, err := openRetainedCheckoutFile(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	content, err := io.ReadAll(io.LimitReader(f, maxAttachment+1))
	if err != nil || len(content) > maxAttachment {
		return nil, fmt.Errorf("cannot read the bounded patch postimage %q", name)
	}
	return content, nil
}
