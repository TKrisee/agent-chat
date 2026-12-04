package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
)

type retainedCheckoutEvidence struct {
	Path, Identity, ManifestPath, ManifestSHA256 string
}

type retainedCheckoutOrigin struct {
	work                  job
	receipt, review, root string
}

const retainedCheckoutManifestName = "retained-checkout.tsv"
const maxRetainedCheckoutManifest = 32 << 20

func (s *Service) retainedCheckoutSource(tx *sql.Tx, project, po, worker, sourceJob, acceptedReport, relativePath string) (retainedCheckoutEvidence, error) {
	fail := func(err error) (retainedCheckoutEvidence, error) {
		return retainedCheckoutEvidence{}, fmt.Errorf("%w: retained checkout evidence: %v", errConflict, err)
	}
	if !clientID.MatchString(sourceJob) || !clientID.MatchString(acceptedReport) || !candidateSourcePath(relativePath) {
		return fail(errors.New("the exact reviewed work, acceptance and checkout-relative path are required"))
	}
	origin, err := s.retainedCheckoutOrigin(tx, project, po, worker, sourceJob, acceptedReport)
	if err != nil {
		return fail(err)
	}
	checkout := filepath.Join(origin.work.Request.Workspace, filepath.FromSlash(relativePath))
	identity, err := workspaceIdentity(checkout)
	if err != nil {
		return fail(err)
	}
	if err := s.retainedCheckoutIdentity(checkout, identity); err != nil {
		return fail(err)
	}
	evidence := retainedCheckoutEvidence{Path: checkout, Identity: identity}
	var manifestID string
	var manifest []byte
	err = tx.QueryRow(`SELECT a.id,a.content FROM attachments a
	 JOIN message_attachments reviewed ON reviewed.attachment_id=a.id AND reviewed.message_id=?
	 WHERE a.message_id=? AND a.name=?
	 AND (SELECT count(*) FROM attachments duplicate WHERE duplicate.message_id=a.message_id AND duplicate.name=a.name)=1
	 AND a.media_type IN ('text/tab-separated-values','text/plain') AND length(a.content) BETWEEN 1 AND ?`,
		acceptedReport, origin.receipt, retainedCheckoutManifestName, maxRetainedCheckoutManifest).Scan(&manifestID, &manifest)
	if err == nil {
		files, err := parseTypedRetainedManifest(manifest, relativePath)
		if err != nil {
			return fail(err)
		}
		if err := verifyRetainedCheckoutFiles(checkout, files); err != nil {
			return fail(err)
		}
		evidence.ManifestPath = "attachment:" + manifestID
		evidence.ManifestSHA256 = retainedManifestDigest(files)
	} else if errors.Is(err, sql.ErrNoRows) {
		var typed bool
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM attachments WHERE message_id=? AND name=?)", origin.receipt, retainedCheckoutManifestName).Scan(&typed)
		if err != nil || typed {
			return fail(errors.New("the typed checkout manifest is unreviewed, malformed or ambiguous"))
		}
		evidence, err = s.retainedLegacyCheckout(tx, origin, project, po, evidence)
		if err != nil {
			return fail(err)
		}
	} else {
		return fail(err)
	}
	if err := s.retainedCheckoutIdentity(checkout, identity); err != nil {
		return fail(err)
	}
	return evidence, nil
}

func (s *Service) retainedCheckoutOrigin(tx *sql.Tx, project, po, worker, sourceJob, acceptedReport string) (retainedCheckoutOrigin, error) {
	var out retainedCheckoutOrigin
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", sourceJob))
	if err != nil {
		return out, err
	}
	if err := raw.decodeRequest(); err != nil {
		return out, err
	}
	j := raw.job
	if j.Project != project || j.Agent != worker || j.Kind != "work" || j.Status != "completed" ||
		j.Request.ID != j.ID || j.Request.AgentID != worker || j.Request.ProjectID != project ||
		j.Request.Role != "worker" || j.Request.Kind != "work" || j.Request.TaskID != j.Task {
		return out, errors.New("the source job is not the appointed worker's completed work")
	}
	err = tx.QueryRow(`SELECT checked.source_id,checked.id,root.path
	 FROM accepted_task_reports accepted
	 JOIN messages published ON published.id=accepted.message_id AND published.task_id=accepted.task_id
	  AND published.role='po' AND published.sender=? AND published.project_id=?
	 JOIN tasks accepted_task ON accepted_task.id=accepted.task_id AND accepted_task.project_id=published.project_id
	  AND accepted_task.status='completed' AND accepted_task.owner_id=published.sender
	 JOIN jobs checked ON checked.id=accepted.job_id AND checked.kind='review' AND checked.status='completed'
	  AND COALESCE(checked.diagnostic,'')='' AND checked.agent_id=published.sender AND checked.project_id=published.project_id
	 JOIN jobs old ON old.id=? AND old.task_id=checked.task_id AND old.rowid<checked.rowid AND old.result IS NOT NULL AND COALESCE(old.diagnostic,'')=''
	 JOIN tasks child ON child.id=old.task_id AND child.status='completed' AND child.owner_id=published.sender AND child.project_id=old.project_id
	 JOIN po_work_items item ON item.child_task_id=child.id AND accepted.task_id IN (child.id,item.parent_task_id)
	 JOIN projects p ON p.id=old.project_id AND p.po_id=published.sender AND p.stopped=0
	 JOIN agents owner ON owner.id=p.po_id AND owner.project_id=p.id AND owner.role='po'
	 JOIN agents member ON member.id=old.agent_id AND member.project_id=p.id AND member.role='worker'
	 JOIN messages receipt ON receipt.id=checked.source_id AND receipt.sender=old.agent_id AND receipt.recipient=p.po_id
	  AND receipt.role='worker' AND receipt.project_id=p.id AND receipt.task_id=child.id AND receipt.room_id=?
	 JOIN persistent_project_workspaces root ON root.project_id=p.id
	 WHERE accepted.message_id=?
	  AND (SELECT count(*) FROM jobs attempt WHERE attempt.task_id=child.id AND attempt.kind='work')=1
	  AND (SELECT count(*) FROM messages candidate WHERE candidate.task_id=child.id AND candidate.sender=old.agent_id
	   AND candidate.recipient=p.po_id AND candidate.role='worker')=1
	  AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (child.id,accepted.task_id,item.parent_task_id))
	   OR (r.kind='agent' AND r.id IN (p.po_id,old.agent_id)) OR (r.kind='job' AND r.id IN (old.id,checked.id)))`,
		po, project, sourceJob, directRoom(worker, po), acceptedReport).Scan(&out.receipt, &out.review, &out.root)
	if err != nil {
		return out, err
	}
	managed, err := s.verifyCleanWorkspace(tx, j)
	if err != nil {
		return out, err
	}
	if !managed || j.Request.Workspace != filepath.Join(out.root, "clean", sourceJob) {
		return out, errors.New("the source has no exact checked clean workspace binding")
	}
	var clean bool
	if err := tx.QueryRow("SELECT blocked=0 FROM clean_workspace_jobs WHERE job_id=?", sourceJob).Scan(&clean); err != nil {
		return out, err
	}
	if !clean {
		return out, errors.New("the original clean workspace is fenced")
	}
	out.work = j
	return out, nil
}

func (s *Service) retainedCheckoutIdentity(checkout, identity string) error {
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return err
	}
	actual, err := filepath.EvalSymlinks(checkout)
	if err != nil || actual != checkout || !pathContains(base, checkout) || checkout == base {
		return errors.New("checkout containment or symlink changed")
	}
	observed, err := workspaceIdentity(checkout)
	if err != nil || identity == "" || observed != identity {
		return errors.New("checkout inode identity changed")
	}
	return nil
}

func retainedBytesSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
