package service

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type invalidWorkerReferenceError struct{ reason string }

func (e invalidWorkerReferenceError) Error() string {
	return "Worker reference unavailable before launch; " + e.reason
}
func (invalidWorkerReferenceError) PermanentNoLaunch() bool { return true }
func invalidWorkerReference(reason string) error            { return invalidWorkerReferenceError{reason: reason} }

func referenceAuthorizingJob(tx *sql.Tx, id string) (job, error) {
	j, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.id=?`, id))
	if err != nil {
		return job{}, err
	}
	if err = j.decodeRequest(); err != nil {
		return job{}, invalidWorkerReference("authorizing request invalid")
	}
	return j.job, nil
}

// Carry only grants from the exact prior same-parent work item. The later
// workspace reservation proves the retained allocation in the same transaction.
func (s *Service) carryWorkerReferences(tx *sql.Tx, current job, po agent, worker, target, predecessor string) error {
	rows, err := tx.Query(`SELECT i.attachment_id,i.po_job_id,i.sha256,i.size,a.content FROM jobs old JOIN tasks child ON child.id=old.task_id JOIN po_work_items w ON w.child_task_id=child.id JOIN worker_reference_inputs i ON i.source_id=old.source_id JOIN attachments a ON a.id=i.attachment_id WHERE old.id=? AND old.kind='work' AND old.status='completed' AND old.agent_id=? AND old.project_id=? AND w.parent_task_id=? ORDER BY i.attachment_id`, predecessor, worker, current.Project, current.Task)
	if err != nil {
		return err
	}
	type item struct {
		id, owner, digest string
		size              int
		content           []byte
	}
	var items []item
	for rows.Next() {
		var x item
		if err = rows.Scan(&x.id, &x.owner, &x.digest, &x.size, &x.content); err != nil {
			rows.Close()
			return err
		}
		items = append(items, x)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if !current.Request.ReferenceSelection || len(items) > 32 {
		return workItemPlanning("reference carry-forward unavailable for this turn")
	}
	groups := map[string][]string{}
	for _, x := range items {
		sum := sha256.Sum256(x.content)
		if len(x.content) != x.size || hex.EncodeToString(sum[:]) != x.digest {
			return workItemPlanning("previously shared reference changed")
		}
		groups[x.owner] = append(groups[x.owner], x.id)
	}
	for owner, ids := range groups {
		original, err := referenceAuthorizingJob(tx, owner)
		if err != nil {
			return err
		}
		if original.Status != "completed" || original.Agent != po.ID || original.Task != current.Task || original.Project != current.Project {
			return workItemPlanning("reference authority changed")
		}
		var diagnostic string
		if err = tx.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, original.ID).Scan(&diagnostic); err != nil {
			return err
		}
		if diagnostic != "" {
			ok, e := recoveredPlanAssignment(tx, original.ID, diagnostic)
			if e != nil {
				return e
			}
			if !ok {
				return workItemPlanning("reference authority was rejected")
			}
		}
		if err = s.shareWorkerReferences(tx, original, po, target, ids, false); err != nil {
			return err
		}
	}
	for _, x := range items {
		if _, err = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?) ON CONFLICT DO NOTHING`, target, x.id); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO worker_reference_inputs(source_id,attachment_id,po_job_id,sha256,size) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, target, x.id, x.owner, x.digest, x.size); err != nil {
			return err
		}
	}
	var count, total int
	if err = tx.QueryRow(`SELECT count(*),COALESCE(sum(size),0) FROM worker_reference_inputs WHERE source_id=?`, target).Scan(&count, &total); err != nil {
		return err
	}
	if count > 32 || total > maxAttachmentBytes {
		return workItemPlanning("worker references exceed attachment size limits")
	}
	return nil
}

// reviewedWorkerReferenceEligible is the shared entitlement for a privately
// delivered reviewed worker file. Discovery additionally pins the exact review
// and worker receipt; ordinary selection retains its existing behavior.
func reviewedWorkerReferenceEligible(tx *sql.Tx, file, project, po, receipt, review string) (bool, error) {
	var n int
	err := tx.QueryRow(`
		SELECT count(*) FROM messages m
		JOIN message_attachments link ON link.message_id=m.id AND link.attachment_id=?
		JOIN agents w ON w.id=m.sender AND w.role='worker' AND w.project_id=m.project_id
		JOIN tasks t ON t.id=m.task_id AND t.project_id=m.project_id AND t.status='completed'
		JOIN projects p ON p.id=m.project_id AND p.po_id=m.recipient
		JOIN jobs work ON work.task_id=t.id AND work.project_id=p.id AND work.agent_id=w.id
			AND work.kind='work' AND work.status='completed' AND COALESCE(work.diagnostic,'')='' AND work.result IS NOT NULL
		JOIN messages input ON input.id=work.source_id AND input.task_id=t.id AND input.project_id=p.id AND m.seq>input.seq
		JOIN jobs review ON review.source_id=m.id AND review.task_id=t.id AND review.project_id=p.id AND review.agent_id=p.po_id
			AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')='' AND review.rowid>work.rowid
		WHERE p.id=? AND p.po_id=? AND (?='' OR (m.id=? AND review.id=?))
			AND m.role='worker' AND m.room_id='dm:'||CASE WHEN m.sender<m.recipient
				THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END
			AND (SELECT count(*) FROM jobs x WHERE x.task_id=t.id AND x.kind='work')=1
			AND (SELECT count(*) FROM messages x WHERE x.task_id=t.id AND x.sender=w.id AND x.recipient=p.po_id AND x.role='worker')=1
			AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
				OR (r.kind='agent' AND r.id IN (w.id,p.po_id)) OR (r.kind='job' AND r.id IN (work.id,review.id)))`,
		file, project, po, receipt, receipt, review).Scan(&n)
	return n == 1, err
}

// shareWorkerReferences authorizes only explicit immutable attachment IDs. The
// child source is the durable sharing boundary; no source message text is copied.
func (s *Service) shareWorkerReferences(tx *sql.Tx, j job, po agent, childSource string, ids []string, store bool) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 32 {
		return workItemPlanning("at most 32 worker references")
	}
	var candidateIDs []string
	if len(j.Request.LocalCandidateReportIDs) != 0 {
		if !j.Request.IsolatedDirectAssignment || !j.Request.IsolatedOperatorIntake || j.Kind != "assignment" || po.ID != j.Agent {
			return workItemPlanning("candidate reference authority is unavailable")
		}
		var err error
		if len(j.Request.LocalCandidateIssueKeys) != 0 {
			candidateIDs, _, err = supplementalCandidateReferences(tx, j, j.Request.LocalCandidateReportIDs)
		} else {
			candidateIDs, err = candidateReportReferences(tx, j.Project, po.ID, j.Request.LocalCandidateReportIDs)
		}
		if err != nil {
			return err
		}
		j.Request.ReferenceSelection = true
	} else if j.Request.IsolatedOperatorIntake {
		grant, bound, err := readIsolatedIntakeBinding(tx, j)
		if err != nil {
			return err
		}
		rootGrant, active, err := readRootCleanHandoff(tx, grant.Origin)
		if err != nil {
			return err
		}
		if !bound || !active || !slices.Equal(ids, rootGrant.References) {
			return workItemPlanning("reference IDs exceed the exact clean handoff grant")
		}
		if _, current, err := validIsolatedDirectAssignment(tx, j); err != nil {
			return err
		} else if !current {
			return workItemPlanning("the clean handoff reference authority changed")
		}
		j.Request.ReferenceSelection = true
	}
	stalled := j.Kind == runtimeapi.BacklogPlanKind && j.Request.BacklogPlan != nil && j.Request.BacklogPlan.PreparationOnly &&
		j.Task == j.Request.BacklogPlan.ParentTaskID && po.ID == j.Agent
	if !(j.Request.ReferenceSelection || stalled) || j.Request.FastHandoff || j.Kind == "po_coordination" || j.Request.ReportOnly || j.Request.ChildReceiptOnly || j.Request.ChildHoldReview || j.Request.ParentHoldProgressReview || j.Request.POIntake || j.Request.LocalHoldSupervisor || len(j.Request.ReviewBatch) != 0 {
		return workItemPlanning("references unavailable for this restricted turn")
	}
	var assignment string
	if !stalled {
		var err error
		assignment, err = s.poAssignmentSource(tx, j, po.ID)
		if err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	total := 0
	for _, id := range ids {
		if !continuationID.MatchString(id) || seen[id] {
			return workItemPlanning("reference IDs must be unique attachment IDs")
		}
		seen[id] = true
		var content []byte
		if err := tx.QueryRow(`SELECT content FROM attachments WHERE id=?`, id).Scan(&content); err == sql.ErrNoRows {
			return workItemPlanning("reference attachment unavailable")
		} else if err != nil {
			return err
		}
		total += len(content)
		if len(content) > maxAttachment || total > maxAttachmentBytes {
			return workItemPlanning("worker references exceed attachment size limits")
		}
		if len(j.Request.LocalCandidateReportIDs) != 0 && !slices.Contains(candidateIDs, id) {
			return workItemPlanning("reference is outside the exact accepted candidate reports")
		}
		allowed := false
		if stalled {
			current, err := currentStalledReference(tx, j, po.ID, id, content)
			if err != nil {
				return err
			}
			if !current {
				return workItemPlanning("reference is unavailable on the exact saved backlog parent")
			}
			allowed = true
		}
		// Current context is already room-filtered; require exact attachment link
		// and explicit same-project group or task-scoped operator/Root assignment.
		for _, m := range j.Request.Context {
			if allowed {
				break
			}
			pinned := false
			for _, ref := range m.Attachments {
				if ref.ID == id {
					pinned = true
					break
				}
			}
			if !pinned {
				continue
			}
			var n int
			err := tx.QueryRow(`SELECT count(*) FROM messages m JOIN message_attachments l ON l.message_id=m.id AND l.attachment_id=? WHERE m.id=? AND m.project_id=? AND ((m.room_id=? AND m.recipient=? AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=m.project_id AND m.seq<=r.operator_seq) AND ((m.sender='operator' AND m.role='operator') OR `+groupMemberSender+`)) OR (m.id=? AND m.sender='root' AND m.recipient=? AND m.role='root' AND m.task_id=?) OR (m.sender='operator' AND m.recipient=? AND m.role='operator' AND m.task_id=? AND m.room_id=?))`, id, m.ID, j.Project, groupPrefix+j.Project, groupPrefix+j.Project, assignment, po.ID, j.Task, po.ID, j.Task, directRoom(operator, po.ID)).Scan(&n)
			if err != nil {
				return err
			}
			if n == 1 {
				allowed = true
				break
			}
		}
		if !allowed {
			eligible, err := reviewedWorkerReferenceEligible(tx, id, j.Project, po.ID, "", "")
			if err != nil {
				return err
			}
			allowed = eligible
		}
		if !allowed {
			if j.Request.ArtifactRecovery {
				var child string
				if err := tx.QueryRow(`SELECT task_id FROM messages WHERE id=? AND project_id=? AND sender=? AND role='po'`, childSource, j.Project, po.ID).Scan(&child); err != nil {
					return err
				}
				replacement, err := verifiedPlanArtifact(tx, j, "", child)
				if err != nil {
					return err
				}
				allowed = replacement != "" && replacement == id
			}
		}
		if !allowed {
			return workItemPlanning("reference is not authorized for this task")
		}
		if !store {
			continue
		}
		sum := sha256.Sum256(content)
		if _, err := tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, childSource, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO worker_reference_inputs(source_id,attachment_id,po_job_id,sha256,size) VALUES(?,?,?,?,?)`, childSource, id, j.ID, hex.EncodeToString(sum[:]), len(content)); err != nil {
			return err
		}
	}
	return nil
}

// bindWorkerReferencePaths replaces only this child source's approved references.
func (s *Service) bindWorkerReferencePaths(tx *sql.Tx, source, jobID string, context []runtimeapi.Message) (string, error) {
	rows, err := tx.Query(`SELECT attachment_id,sha256 FROM worker_reference_inputs WHERE source_id=? ORDER BY attachment_id`, source)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	allowed := map[string]bool{}
	var digests []string
	for rows.Next() {
		var id, digest string
		if err := rows.Scan(&id, &digest); err != nil {
			return "", err
		}
		allowed[id] = true
		digests = append(digests, id+" sha256="+digest)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(allowed) == 0 {
		return "", nil
	}
	found := map[string]bool{}
	for i := range context {
		refs := context[i].Attachments[:0]
		for _, ref := range context[i].Attachments {
			if context[i].ID == source && allowed[ref.ID] {
				ref.Path = filepath.Join(s.dir, "scratch", jobID, "references", ref.ID)
				ref.SourcePath = ""
				refs = append(refs, ref)
				found[ref.ID] = true
			}
		}
		context[i].Attachments = refs
	}
	if len(found) != len(allowed) {
		return "", fmt.Errorf("%w: worker reference context unavailable", errWorkflow)
	}
	return strings.Join(digests, "\n"), nil
}

func workerReferencePath(root, jobID, id string) string {
	return filepath.Join(root, "scratch", jobID, "references", id)
}
func validWorkerReferencePath(path, root, jobID, id string) bool {
	return path == workerReferencePath(root, jobID, id) && !strings.ContainsAny(id, "/\\")
}

// Keep the service-owned storage lifecycle without granting a writable scratch
// directory. The native standing-source sandbox gets only the exact files.
func (s *Service) prepareStandingWorkerReferences(j *job) error {
	selected, err := querySlice(s.db, `SELECT attachment_id FROM worker_reference_inputs WHERE source_id=? ORDER BY attachment_id`,
		func(row *sql.Rows) (string, error) {
			var id string
			err := row.Scan(&id)
			return id, err
		}, j.Source)
	if err != nil {
		return err
	}
	found := make(map[string]bool, len(selected))
	for i := range j.Request.Context {
		msg := &j.Request.Context[i]
		refs := msg.Attachments[:0]
		for _, ref := range msg.Attachments {
			if msg.ID != j.Source || !slices.Contains(selected, ref.ID) {
				continue
			}
			if found[ref.ID] || !continuationID.MatchString(ref.ID) || !validWorkerReferencePath(ref.Path, s.dir, j.ID, ref.ID) {
				return invalidWorkerReference("standing source reference context changed")
			}
			found[ref.ID] = true
			ref.SourcePath, ref.InlineText = "", nil
			refs = append(refs, ref)
		}
		msg.Attachments = refs
	}
	if len(found) != len(selected) {
		return invalidWorkerReference("standing source reference context unavailable")
	}
	if len(selected) == 0 {
		return nil
	}
	if err := s.prepareScratch(j.ID); err != nil {
		return invalidWorkerReference("standing source reference storage unavailable")
	}
	return nil
}

// stageWorkerReference uses the job's private scratch directory and never
// replaces an existing file. A changed or partial file withholds the launch.
type referenceQueryRower interface{ QueryRow(string, ...any) *sql.Row }

func (s *Service) stageWorkerReference(db referenceQueryRower, req runtimeapi.Request, msg runtimeapi.Message, ref runtimeapi.AttachmentRef, existingOnly bool) (bool, error) {
	if req.Kind != "work" {
		return false, nil
	}
	var digest, name, media string
	var size int
	var content []byte
	err := db.QueryRow(`SELECT w.sha256,w.size,a.name,a.media_type,a.content FROM worker_reference_inputs w JOIN jobs j ON j.id=? AND j.source_id=w.source_id AND j.kind='work' JOIN attachments a ON a.id=w.attachment_id JOIN message_attachments l ON l.message_id=w.source_id AND l.attachment_id=w.attachment_id WHERE w.source_id=? AND w.attachment_id=?`, req.ID, msg.ID, ref.ID).Scan(&digest, &size, &name, &media, &content)
	if err == sql.ErrNoRows {
		if req.StandingSource != nil || validWorkerReferencePath(ref.Path, s.dir, req.ID, ref.ID) {
			return true, invalidWorkerReference("worker reference binding unavailable")
		}
		return false, nil
	}
	if err != nil {
		return true, err
	}
	standing := req.StandingSource != nil
	validScratch := req.Scratch == filepath.Join(s.dir, "scratch", req.ID)
	if standing {
		validScratch = req.Scratch == "" && ref.SourcePath == "" && ref.InlineText == nil && continuationID.MatchString(ref.ID)
	}
	if !validScratch || !validWorkerReferencePath(ref.Path, s.dir, req.ID, ref.ID) || ref.Name != name || ref.MediaType != media || size != len(content) || size > maxAttachment {
		return true, invalidWorkerReference("worker reference identity changed")
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != digest {
		return true, invalidWorkerReference("worker reference content changed")
	}
	root, err := s.scratchRoot(false)
	if err != nil {
		if existingOnly && errors.Is(err, os.ErrNotExist) {
			return true, invalidWorkerReference("scratch unavailable at start")
		}
		return true, err
	}
	defer root.Close()
	info, err := root.Lstat(req.ID)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return true, invalidWorkerReference("worker reference scratch unavailable")
	}
	jobRoot, err := root.OpenRoot(req.ID)
	if err != nil {
		return true, err
	}
	defer jobRoot.Close()
	if !existingOnly {
		if err = jobRoot.Mkdir("references", 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return true, err
		}
	}
	info, err = jobRoot.Lstat("references")
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return true, invalidWorkerReference("worker reference directory unavailable")
	}
	refs, err := jobRoot.OpenRoot("references")
	if err != nil {
		return true, err
	}
	defer refs.Close()
	readOnly := func(info os.FileInfo) bool {
		return info.Mode().IsRegular() && (!standing || info.Mode().Perm()&0222 == 0)
	}
	if existingOnly {
		info, err = refs.Lstat(ref.ID)
		if err != nil || !readOnly(info) {
			return true, invalidWorkerReference("worker reference missing at start")
		}
		f, e := refs.OpenFile(ref.ID, attachmentOpenFlags, 0)
		if e != nil {
			return true, e
		}
		opened, e := f.Stat()
		if e != nil || !readOnly(opened) || !os.SameFile(info, opened) {
			f.Close()
			return true, invalidWorkerReference("worker reference changed at start")
		}
		actual, e := io.ReadAll(io.LimitReader(f, maxAttachment+1))
		closeErr := f.Close()
		if e != nil {
			return true, e
		}
		if closeErr != nil {
			return true, closeErr
		}
		if !bytes.Equal(actual, content) {
			return true, invalidWorkerReference("worker reference changed at start")
		}
		return true, nil
	}
	mode := os.FileMode(0600)
	if standing {
		mode = 0400
	}
	file, err := refs.OpenFile(ref.ID, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if errors.Is(err, os.ErrExist) {
		info, err = refs.Lstat(ref.ID)
		if err != nil || !readOnly(info) {
			return true, invalidWorkerReference("existing worker reference is not regular")
		}
		f, e := refs.OpenFile(ref.ID, attachmentOpenFlags, 0)
		if e != nil {
			return true, e
		}
		opened, e := f.Stat()
		if e != nil || !readOnly(opened) || !os.SameFile(info, opened) {
			f.Close()
			return true, invalidWorkerReference("worker reference changed during open")
		}
		existing, e := io.ReadAll(io.LimitReader(f, maxAttachment+1))
		closeErr := f.Close()
		if e != nil {
			return true, e
		}
		if closeErr != nil {
			return true, closeErr
		}
		if !bytes.Equal(existing, content) {
			return true, invalidWorkerReference("existing worker reference changed")
		}
		return true, nil
	}
	if err != nil {
		return true, err
	}
	_, err = file.Write(content)
	closeErr := file.Close()
	if err != nil {
		return true, err
	}
	if closeErr != nil {
		return true, closeErr
	}
	return true, nil
}

// verifyWorkerReferencesAtStart repeats the selection ACL and checks staged
// bytes while startMu and the service transaction fence app-owned changes.
func (s *Service) verifyWorkerReferencesAtStart(tx *sql.Tx, worker job) error {
	rows, err := tx.Query(`SELECT attachment_id,po_job_id FROM worker_reference_inputs WHERE source_id=? ORDER BY attachment_id`, worker.Source)
	if err != nil {
		return err
	}
	var ids []string
	groups := map[string][]string{}
	for rows.Next() {
		var id, owner string
		if err = rows.Scan(&id, &owner); err != nil {
			rows.Close()
			return err
		}
		groups[owner] = append(groups[owner], id)
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	preparation, err := s.verifyStalledRevisionReferences(tx, worker, ids)
	if err != nil {
		return err
	}
	if !preparation {
		preparation, err = verifyBacklogPreparationEvidence(tx, worker, groups)
	}
	if err != nil {
		return err
	}
	if !preparation {
		preparation, err = s.verifyStalledBacklogReferences(tx, worker, groups)
		if errors.Is(err, errWorkflow) {
			return invalidWorkerReference("saved preparation reference authorization changed")
		}
		if err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	for poJob, groupIDs := range groups {
		if preparation {
			break
		}
		original, err := referenceAuthorizingJob(tx, poJob)
		if errors.Is(err, sql.ErrNoRows) {
			return invalidWorkerReference("authorizing turn unavailable")
		}
		if err != nil {
			return err
		}
		if original.Status != "completed" || original.Project != worker.Project {
			return invalidWorkerReference("authorizing turn is not settled")
		}
		var diagnostic string
		if err = tx.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, original.ID).Scan(&diagnostic); err != nil {
			return err
		}
		if diagnostic != "" {
			ok, e := recoveredPlanAssignment(tx, original.ID, diagnostic)
			if e != nil {
				return e
			}
			if !ok {
				return invalidWorkerReference("authorizing turn was rejected")
			}
		}
		po, err := getAgent(tx, original.Agent)
		if err != nil {
			if errors.Is(err, errAbsent) {
				return invalidWorkerReference("project owner unavailable")
			}
			return err
		}
		if err = parentTaskOwned(tx, original, po); err != nil {
			if errors.Is(err, errWorkflow) {
				return invalidWorkerReference("project ownership or task authority changed")
			}
			return err
		}
		var bound int
		if err = tx.QueryRow(`SELECT count(*) FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id JOIN messages m ON m.id=? AND m.task_id=child.id AND m.sender=? AND m.recipient=? AND m.role='po' AND m.project_id=child.project_id WHERE i.parent_task_id=? AND child.id=? AND child.project_id=? AND child.owner_id=? AND child.status='queued' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id IN (?,?)) OR (r.kind='job' AND r.id IN (?,?)) OR (r.kind='task' AND r.id IN (?,?)))`, worker.Source, po.ID, worker.Agent, original.Task, worker.Task, worker.Project, worker.Agent, po.ID, worker.Agent, original.ID, worker.ID, original.Task, worker.Task).Scan(&bound); err != nil {
			return err
		}
		if bound != 1 {
			return invalidWorkerReference("worker assignment binding changed")
		}
		if err = s.shareWorkerReferences(tx, original, po, worker.Source, groupIDs, false); err != nil {
			if errors.Is(err, errWorkflow) {
				return invalidWorkerReference("source authorization changed")
			}
			return err
		}
	}
	found := map[string]bool{}
	for _, msg := range worker.Request.Context {
		for _, ref := range msg.Attachments {
			if msg.ID != worker.Source {
				continue
			}
			selected, e := s.stageWorkerReference(tx, worker.Request, msg, ref, true)
			if e != nil {
				return e
			}
			if selected {
				found[ref.ID] = true
			}
		}
	}
	if len(found) != len(ids) {
		return invalidWorkerReference("staged input binding changed")
	}
	for _, id := range ids {
		if !found[id] {
			return invalidWorkerReference("staged input missing")
		}
	}
	return nil
}
