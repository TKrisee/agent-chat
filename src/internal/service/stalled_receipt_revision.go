package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type stalledRevisionScope struct {
	parent, issue, revision, receipt, worker, work, source string
	standingSource                                         standingBacklogSource
	inputs                                                 []stalledRevisionInput
}

func (s *Service) currentStalledRevisionScope(tx *sql.Tx, review job) (stalledRevisionScope, bool, error) {
	var scope stalledRevisionScope
	if review.Kind != "review" || !review.Request.IndependentReviewIsolation || review.Request.BlockedParentReceiptReview ||
		review.Request.ReceiptEvidenceReassessment || len(review.Request.ReviewBatch) != 0 {
		return scope, false, nil
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: review.Task})
	if err != nil || !bound || !current {
		return scope, false, err
	}
	valid, err := s.validIndependentReview(tx, review)
	if err != nil || !valid {
		return scope, false, err
	}
	var snapshot, oldSource string
	err = tx.QueryRow(`SELECT b.id,b.parent_id,r.issue_id,r.revision,c.receipt_id,w.agent_id,w.id,w.source_id,COALESCE(src.standing_source_id,'')
		FROM independent_review_workspaces c
		JOIN backlog_stall_preparation_rows r ON r.child_id=c.child_task_id
		JOIN backlog_snapshots b ON b.id=r.snapshot_id AND b.project_id=c.project_id AND b.po_id=c.po_id
		JOIN jobs w ON w.id=c.work_job_id AND w.task_id=c.child_task_id AND w.project_id=c.project_id
		 AND w.kind='work' AND w.status='completed' AND COALESCE(w.diagnostic,'')=''
		JOIN clean_workspace_jobs clean ON clean.job_id=w.id AND clean.project_id=w.project_id AND clean.agent_id=w.agent_id AND clean.blocked=0
		LEFT JOIN standing_backlog_source_jobs src ON src.job_id=w.id
		WHERE c.job_id=? AND c.blocked=0
		 AND NOT EXISTS(SELECT 1 FROM accepted_task_reports a WHERE a.task_id=c.child_task_id)
		 AND NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions x WHERE x.prior_receipt_id=c.receipt_id OR x.review_job_id=?)
		 AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.child_task_id AND x.id<>? AND x.status IN ('pending','submitted','running','uncertain'))
		 AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.agent_id=w.agent_id AND x.status='uncertain')
		 AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults f WHERE f.project_id=w.project_id AND f.agent_id=w.agent_id)
		 AND NOT EXISTS(SELECT 1 FROM agent_model_providers p WHERE p.agent_id=w.agent_id)
		 AND NOT EXISTS(SELECT 1 FROM project_workspace_roots p WHERE p.project_id=w.project_id)`, review.ID, review.ID, review.ID).
		Scan(&snapshot, &scope.parent, &scope.issue, &scope.revision, &scope.receipt, &scope.worker, &scope.work, &scope.source, &oldSource)
	if errors.Is(err, sql.ErrNoRows) {
		return scope, false, nil
	}
	if err != nil {
		return scope, false, err
	}
	if oldSource != "" {
		scope.standingSource, err = currentStandingSource(tx, snapshot)
		if errors.Is(err, sql.ErrNoRows) {
			return scope, false, nil
		}
		if err != nil || scope.standingSource.id != oldSource {
			return scope, false, err
		}
	}
	if scope.inputs, err = stalledRevisionInputs(tx, scope); err != nil {
		if errors.Is(err, errWorkflow) {
			return scope, false, nil
		}
		return scope, false, err
	}
	return scope, true, nil
}

func (scope stalledRevisionScope) offer() runtimeapi.ReceiptRevisionOffer {
	return runtimeapi.ReceiptRevisionOffer{ReceiptID: scope.receipt, WorkerID: scope.worker, IssueID: scope.issue}
}

func (s *Service) requestStalledReceiptRevision(tx *sql.Tx, review job, result runtimeapi.Result, files []attachmentData) error {
	if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 || review.Request.ReceiptRevision == nil {
		return workItemPlanning("a receipt revision requires one exact standalone review decision")
	}
	action := result.Actions[0]
	shape := action
	shape.Body = "Correct the specified issue."
	shape.ReceiptRevisionExpectedResult = ""
	shape.ReceiptRevisionObserved = ""
	shape.ReceiptRevisionRequired = ""
	if !runtimeapi.ReceiptRevisionActionValid(shape, review.Project) {
		return workItemPlanning("a receipt revision may contain only a bounded correction")
	}
	scope, current, err := s.stalledRevisionAuthority(tx, review)
	if err != nil {
		return err
	}
	if !current {
		return errStalledReceiptScopeChanged
	}
	if !stalledRevisionContentPresent(action, review.Request, scope) {
		return errStalledReceiptCorrectionMissing
	}
	po, err := getAgent(tx, review.Agent)
	if err != nil {
		return err
	}
	repeated, err := stalledIdenticalCorrection(tx, review, scope, action)
	if err != nil {
		return err
	}
	if repeated {
		return errStalledReceiptCorrectionRepeated
	}
	originalBrief, err := stalledOriginalBrief(tx, review, scope)
	if err != nil {
		return err
	}

	brief := fmt.Sprintf("Revise only your prior submission for saved issue %s at revision %s. Prior submission: %s. Use the original private receipt files and the original authorized inputs staged with this request. Preserve originals. Return corrected files through normal review. Work only in this clean workspace; there is no new source, build, network, publication or held workspace authority. Preserve the following original assigned scope and acceptance requirements: %q. %s%s",
		scope.issue, scope.revision, scope.receipt, originalBrief, stalledRevisionCorrectionHeading, action.Body)
	if review.Request.StalledReceiptDecision {
		brief += stalledRevisionExpectedHeading + strings.TrimSpace(action.ReceiptRevisionExpectedResult)
		brief += stalledRevisionObservedHeading + strings.TrimSpace(action.ReceiptRevisionObserved)
		brief += stalledRevisionRequiredHeading + strings.TrimSpace(action.ReceiptRevisionRequired)
	}
	assignment := runtimeapi.Action{Type: "queue_worker", Project: review.Project, Recipient: scope.worker, Body: brief}
	source := newID()
	inputs := scope.inputs
	if err := s.queueWorkerWithSource(tx, review, po, assignment, source, func() error {
		for _, ref := range inputs {
			if _, err := tx.Exec("INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)", source, ref.id); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO worker_reference_inputs(source_id,attachment_id,po_job_id,sha256,size) VALUES(?,?,?,?,?)", source, ref.id, review.ID, ref.digest, ref.size); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.verifyOriginalStalledRevisionReferences(tx, review.Task, review.Project); err != nil {
		var unavailable invalidWorkerReferenceError
		if errors.Is(err, errWorkflow) || errors.As(err, &unavailable) {
			return errStalledRevisionUnavailable
		}
		return err
	}
	if err := s.bindCleanWorkspace(tx, review.Project, scope.worker, source); err != nil {
		return err
	}
	if scope.standingSource.id != "" {
		if err := bindStandingSourceToWork(tx, scope.standingSource, source); err != nil {
			return err
		}
	}
	created, err := tx.Exec(`INSERT INTO stalled_receipt_revisions(prior_receipt_id,prior_work_job_id,review_job_id,work_job_id)
		SELECT ?,?,?,id FROM jobs WHERE source_id=? AND agent_id=? AND task_id=? AND kind='work' AND status='pending'`,
		scope.receipt, scope.work, review.ID, source, scope.worker, review.Task)
	if err != nil {
		return err
	}
	n, err := created.RowsAffected()
	if err == nil && n != 1 {
		return workItemPlanning("the exact revision worker assignment was not reserved")
	}
	return err
}

type stalledRevisionInput struct {
	id, digest string
	size       int
}

func stalledRevisionInputs(tx *sql.Tx, scope stalledRevisionScope) ([]stalledRevisionInput, error) {
	rows, err := querySlice(tx, `SELECT a.id,a.content,'' prior_digest,0 prior_size FROM attachments a
		JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
		WHERE a.message_id=?
		UNION ALL SELECT a.id,a.content,inputs.sha256,inputs.size FROM worker_reference_inputs inputs
		JOIN attachments a ON a.id=inputs.attachment_id
		WHERE inputs.source_id=? ORDER BY 1 LIMIT 65`, func(r *sql.Rows) (stalledRevisionInput, error) {
		var ref stalledRevisionInput
		var bytes []byte
		var prior string
		var size int
		if err := r.Scan(&ref.id, &bytes, &prior, &size); err != nil {
			return ref, err
		}
		ref.size = len(bytes)
		sum := sha256.Sum256(bytes)
		ref.digest = hex.EncodeToString(sum[:])
		if prior != "" && (prior != ref.digest || size != ref.size) {
			return ref, workItemPlanning("an original authorized reference changed")
		}
		return ref, nil
	}, scope.receipt, scope.source)
	if err != nil {
		return nil, err
	}
	var total int
	prior := ""
	inputs := rows[:0]
	for _, ref := range rows {
		if ref.id == prior {
			continue
		}
		total += ref.size
		if len(inputs) == 32 || ref.size > maxAttachment || total > maxAttachmentBytes {
			return nil, workItemPlanning("original receipt and its authorized input files exceed reference limits")
		}
		inputs = append(inputs, ref)
		prior = ref.id
	}
	return inputs, nil
}

func (s *Service) verifyStalledRevisionReferences(tx *sql.Tx, worker job, ids []string) (bool, error) {
	var scope stalledRevisionScope
	var po, reviewProject, source, status, diagnostic string
	err := tx.QueryRow(`SELECT revision.prior_receipt_id,prior.source_id,prior.id,review.agent_id,review.project_id,review.status,COALESCE(review.diagnostic,''),assigned.source_id
		FROM stalled_receipt_revisions revision JOIN jobs prior ON prior.id=revision.prior_work_job_id
		JOIN jobs review ON review.id=revision.review_job_id AND review.task_id=prior.task_id
		JOIN jobs assigned ON assigned.id=revision.work_job_id AND assigned.task_id=prior.task_id
		 AND assigned.project_id=prior.project_id AND assigned.agent_id=prior.agent_id
		JOIN tasks child ON child.id=assigned.task_id AND child.owner_id=assigned.agent_id AND child.status='queued'
		JOIN projects p ON p.id=assigned.project_id AND p.po_id=review.agent_id AND p.stopped=0
		JOIN clean_workspace_jobs clean ON clean.job_id=assigned.id AND clean.project_id=p.id AND clean.agent_id=assigned.agent_id AND clean.blocked=0
		WHERE revision.work_job_id=? AND assigned.project_id=? AND assigned.agent_id=? AND assigned.task_id=?
		 AND revision.result_receipt_id IS NULL
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id IN (review.agent_id,assigned.agent_id))
		  OR (r.kind='job' AND r.id IN (assigned.id,review.id,prior.id)) OR (r.kind='task' AND r.id=child.id))
		 AND NOT EXISTS(SELECT 1 FROM agent_model_providers r WHERE r.agent_id=assigned.agent_id)
         AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults r WHERE r.project_id=assigned.project_id AND r.agent_id=assigned.agent_id)
         AND NOT EXISTS(SELECT 1 FROM project_workspace_roots r WHERE r.project_id=assigned.project_id)`,
		worker.ID, worker.Project, worker.Agent, worker.Task).
		Scan(&scope.receipt, &scope.source, &scope.work, &po, &reviewProject, &status, &diagnostic, &source)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM stalled_receipt_revisions WHERE work_job_id=?)", worker.ID).Scan(&exists)
		if err == nil && exists {
			err = invalidWorkerReference("receipt revision authority changed")
		}
		return exists, err
	}
	if err != nil {
		return true, err
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, worker)
	if err != nil {
		return true, err
	}
	if !bound || !current || reviewProject != worker.Project || status != "completed" || diagnostic != "" || source != worker.Source {
		return true, invalidWorkerReference("receipt revision decision or saved scope changed")
	}
	if err := s.verifyOriginalStalledRevisionReferences(tx, worker.Task, worker.Project); err != nil {
		return true, invalidWorkerReference("original saved reference authorization changed")
	}
	inputs, err := stalledRevisionInputs(tx, scope)
	if err != nil {
		return true, invalidWorkerReference("original revision inputs unavailable")
	}
	if len(inputs) != len(ids) {
		return true, invalidWorkerReference("receipt revision input count changed")
	}
	for i, ref := range inputs {
		if ref.id != ids[i] {
			return true, invalidWorkerReference("receipt revision input selection changed")
		}
		var digest string
		var size int
		if err := tx.QueryRow("SELECT sha256,size FROM worker_reference_inputs WHERE source_id=? AND attachment_id=?", worker.Source, ref.id).Scan(&digest, &size); err != nil {
			return true, err
		}
		if digest != ref.digest || size != ref.size {
			return true, invalidWorkerReference("receipt revision input bytes changed")
		}
	}
	return true, nil
}

var errStalledRevisionUnavailable = workItemPlanning("the original receipt inputs or worker route changed before revision admission")

const stalledReceiptRevisionRecovery = "Private reassessment of the exact prior receipt. Decide from the original files whether to accept, request a bounded correction from the original worker, or defer with the concrete reason. The prior review proposal did not apply. Do not send progress or files to Root."

func privateStalledReceiptReassessment(instructions string) bool {
	return strings.HasPrefix(instructions, stalledReceiptContentRecovery) || strings.HasPrefix(instructions, stalledReceiptRevisionRecovery)
}

// The original non-revision work is the authority for outside receipt inputs.
// New attachments in a revision chain never stand in for that authority.
func (s *Service) verifyOriginalStalledRevisionReferences(tx *sql.Tx, task, project string) error {
	original, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs j WHERE j.task_id=? AND j.project_id=? AND j.kind='work' ORDER BY j.rowid LIMIT 1", task, project))
	if err != nil {
		return err
	}
	type reference struct{ id, owner string }
	rows, err := querySlice(tx, `SELECT attachment_id,po_job_id FROM worker_reference_inputs WHERE source_id=? ORDER BY attachment_id`, func(r *sql.Rows) (reference, error) {
		var ref reference
		err := r.Scan(&ref.id, &ref.owner)
		return ref, err
	}, original.Source)
	if err != nil {
		return err
	}
	groups := make(map[string][]string)
	for _, ref := range rows {
		groups[ref.owner] = append(groups[ref.owner], ref.id)
	}
	current, err := s.verifyStalledBacklogReferences(tx, original.job, groups)
	if err != nil {
		return err
	}
	if !current {
		return workItemPlanning("the original saved reference grant is unavailable")
	}
	return nil
}

func (s *Service) stalledRevisionAuthority(tx *sql.Tx, review job) (scope stalledRevisionScope, current bool, err error) {
	_, authority, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: review.Task})
	if err != nil {
		return scope, false, err
	}
	if !authority {
		return scope, false, errStalledReceiptScopeChanged
	}
	custody, err := s.validIndependentReview(tx, review)
	if err != nil {
		return scope, false, err
	}
	if !custody {
		return scope, false, errStalledReceiptScopeChanged
	}

	scope, current, err = s.currentStalledRevisionScope(tx, review)
	if err != nil {
		return scope, false, err
	}
	if !current {
		return scope, false, errStalledRevisionUnavailable
	}
	if *review.Request.ReceiptRevision != scope.offer() {
		return scope, false, errStalledReceiptScopeChanged
	}

	return scope, true, nil
}
