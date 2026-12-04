package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"agentchat/src/internal/runtimeapi"
)

type independentReceipt struct{ parent, receipt, work, input, parentFence string }

// independentReviewReceipt verifies current task ownership and an exact clean
// worker receipt. It never treats the old uncertain review as resolved.
func (s *Service) independentReviewReceipt(tx *sql.Tx, j job) (independentReceipt, bool, error) {
	var out independentReceipt
	if j.Request.Role != "po" || (j.Kind != "review" && j.Kind != "po_followup") || j.Task == "" {
		return out, false, nil
	}
	receipt, err := stalledReviewReceiptSource(tx, j)
	if err != nil {
		return out, false, err
	}
	if j.Kind == "po_followup" {
		var count int
		if err := tx.QueryRow(`SELECT count(*) FROM po_child_receipt_corrections WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&count); err != nil {
			return out, false, err
		}
		if count != 1 {
			return out, false, nil
		}
		f, err := readPOFollowup(tx, j.Source)
		if err != nil {
			return out, false, err
		}
		if f.phase != "review" {
			return out, false, nil
		}
		receipt = f.review
	}
	var n int
	var parentStatus string
	err = tx.QueryRow(`SELECT count(*),COALESCE(min(i.parent_task_id),''),COALESCE(min(w.id),''),COALESCE(min(w.source_id),''),COALESCE(min(parent.status),'') FROM tasks c JOIN po_work_items i ON i.child_task_id=c.id JOIN tasks parent ON parent.id=i.parent_task_id AND parent.status IN ('assigned','blocked') JOIN projects p ON p.id=c.project_id AND p.id=parent.project_id AND p.po_id=? AND p.stopped=0 JOIN messages receipt ON receipt.id=? AND receipt.task_id=c.id AND receipt.project_id=p.id AND receipt.recipient=p.po_id AND receipt.role='worker' JOIN agents worker ON worker.id=receipt.sender AND worker.role='worker' AND worker.project_id=p.id JOIN jobs w ON w.task_id=c.id AND w.agent_id=worker.id AND w.project_id=p.id AND w.kind='work' AND w.status='completed' AND COALESCE(w.diagnostic,'')='' JOIN messages input ON input.id=w.source_id AND input.task_id=c.id AND input.seq<receipt.seq WHERE c.id=? AND c.status='review' AND c.owner_id=p.po_id AND parent.owner_id=p.po_id AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id IN (c.id,parent.id)) AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.status='pending' AND a.task_id IN (c.id,parent.id)) AND (NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions revision JOIN jobs corrected ON corrected.id=revision.work_job_id WHERE corrected.task_id=c.id) OR EXISTS(SELECT 1 FROM stalled_receipt_revisions revision WHERE revision.work_job_id=w.id AND revision.result_receipt_id=receipt.id)) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id IN (p.po_id,worker.id)) OR (r.kind='task' AND r.id IN (c.id,parent.id)) OR (r.kind='job' AND r.id IN (w.id,?)))`, j.Agent, receipt, j.Task, j.ID).Scan(&n, &out.parent, &out.work, &out.input, &parentStatus)
	if err != nil {
		return out, false, err
	}
	if n != 1 {
		return out, false, nil
	}
	out.receipt = receipt
	if parentStatus == "blocked" {
		if j.Kind != "review" {
			return out, false, nil
		}
		out.parentFence, err = blockedParentReceiptFence(tx, j, out.parent)
		if err != nil || out.parentFence == "" {
			return out, false, err
		}
	}
	if _, err = activeReviewWorker(tx, j, j.Agent); errors.Is(err, errWorkflow) {
		return out, false, nil
	} else if err != nil {
		return out, false, err
	}
	parentScope := j
	parentScope.Task = out.parent
	current, err := projectPlanCurrentAtStatus(tx, parentScope, parentStatus)
	if err != nil {
		return out, false, err
	}
	if !current && j.Kind == "review" && parentStatus == "assigned" {
		current, err = s.retainedCheckoutReviewAllowed(tx, j, out.work)
		if err != nil {
			return out, false, err
		}
	}
	if !current && j.Kind == "review" && parentStatus == "assigned" {
		bound, valid, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: j.Task})
		if err != nil {
			return out, false, err
		}
		if bound && valid {
			// A stalled slice belongs to the saved snapshot rather than a
			// direct Root assignment. Verify its exact clean worker receipt.
			scope, err := readBacklogMilestone(tx, j)
			if err != nil {
				return out, false, err
			}
			current = scope.parent == out.parent && scope.receipt == out.receipt
		}
	}
	return out, current, nil
}

// A blocked parent can supply authority for a receipt review only when one
// current-PO pre-apply rejection accounts for the fence. No parent work may
// be active, and the independent receipt itself must have no competing job.
func blockedParentReceiptFence(tx *sql.Tx, j job, parent string) (string, error) {
	var old, diagnostic string
	err := tx.QueryRow(`SELECT old.id,COALESCE(old.diagnostic,'') FROM jobs old
	 JOIN persistent_workspace_jobs pw ON pw.job_id=old.id AND pw.project_id=old.project_id AND pw.agent_id=old.agent_id
	 WHERE old.project_id=? AND old.agent_id=? AND old.task_id=? AND old.status='uncertain' AND old.result IS NULL
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=old.id)
	 AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults f WHERE f.project_id=old.project_id AND f.agent_id=old.agent_id)
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.project_id=old.project_id AND other.agent_id=old.agent_id
	   AND other.status='uncertain' AND other.id<>old.id)
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=old.task_id AND other.id<>old.id
	   AND (other.rowid>old.rowid OR other.status IN ('pending','submitted','running','uncertain')))
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=? AND other.id<>?
	   AND other.status IN ('pending','submitted','running','uncertain'))`, j.Project, j.Agent, parent, j.Task, j.ID).Scan(&old, &diagnostic)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, known := preApplyRejections[diagnostic]; !known {
		return "", nil
	}
	return old, nil
}

// validIndependentReview is called at claim, start and apply. The matching old
// uncertain job remains in its original persistent workspace throughout.
func (s *Service) validIndependentReview(tx *sql.Tx, j job) (bool, error) {
	var old, oldPath, project, po, parent, child, receipt, source, work, input string
	err := tx.QueryRow(`SELECT uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,source_id,work_job_id,work_source_id FROM independent_review_workspaces WHERE job_id=? AND blocked=0`, j.ID).Scan(&old, &oldPath, &project, &po, &parent, &child, &receipt, &source, &work, &input)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !j.Request.IndependentReviewIsolation || j.Project != project || j.Agent != po || j.Task != child || j.Source != source {
		return false, nil
	}
	if j.Request.ID != j.ID || j.Request.AgentID != po || j.Request.ProjectID != project || j.Request.TaskID != child || j.Request.Kind != j.Kind || j.Request.Role != "po" || j.Request.ChildReceiptOnly != (j.Kind == "po_followup") {
		return false, nil
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM jobs old JOIN persistent_workspace_jobs p ON p.job_id=old.id AND p.path=? JOIN clean_workspace_jobs c ON c.job_id=? AND c.path<>p.path WHERE old.id=? AND old.agent_id=? AND old.project_id=? AND old.task_id<>? AND c.project_id=? AND c.agent_id=?`, oldPath, j.ID, old, po, project, child, project, po).Scan(&n)
	if err != nil || n != 1 {
		return false, err
	}
	current, ok, err := s.independentReviewReceipt(tx, j)
	if err != nil || !ok {
		return false, err
	}
	if current.parent != parent || current.receipt != receipt || current.work != work || current.input != input {
		return false, nil
	}
	if j.Kind == "review" && j.Source != receipt {
		var evidence bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM receipt_evidence_requests WHERE reassessment_job_id=?)", j.ID).Scan(&evidence); err != nil {
			return false, err
		}
		if evidence != j.Request.ReceiptEvidenceReassessment {
			return false, nil
		}
	}
	if j.Kind == "review" && j.Source != receipt {
		owner, err := getAgent(tx, j.Agent)
		if err != nil {
			return false, err
		}
		if owner.Provider != "" || owner.Model != j.Request.Model || j.Request.Provider != "" || j.Request.ProviderID != "" {
			return false, nil
		}
	}
	var blockedScoped, oldUncertain bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM independent_blocked_parent_reviews WHERE job_id=?),
	 EXISTS(SELECT 1 FROM jobs WHERE id=? AND status='uncertain')`, j.ID, old).Scan(&blockedScoped, &oldUncertain); err != nil {
		return false, err
	}
	if j.Request.BlockedParentReceiptReview != blockedScoped ||
		(current.parentFence != "" && (!blockedScoped || current.parentFence != old)) ||
		(blockedScoped && oldUncertain && current.parentFence != old) {
		return false, nil
	}
	if len(j.Request.Context) != 2 {
		return false, nil
	}
	seen := map[string]bool{}
	for _, m := range j.Request.Context {
		if m.ID != receipt && m.ID != input {
			return false, nil
		}
		if seen[m.ID] {
			return false, nil
		}
		seen[m.ID] = true
		var sender, role, body string
		if err := tx.QueryRow(`SELECT sender,role,text FROM messages WHERE id=?`, m.ID).Scan(&sender, &role, &body); err != nil {
			return false, err
		}
		if m.Sender != sender || m.Role != role || m.Text != body {
			return false, nil
		}
		var attachmentCount int
		if err := tx.QueryRow(`SELECT count(DISTINCT attachment_id) FROM message_attachments WHERE message_id=?`, m.ID).Scan(&attachmentCount); err != nil {
			return false, err
		}
		if len(m.Attachments) != attachmentCount {
			return false, nil
		}
		attachments := map[string]bool{}
		for _, ref := range m.Attachments {
			if !continuationID.MatchString(ref.ID) || attachments[ref.ID] || ref.SourcePath != "" || ref.Path != filepath.Join(s.dir, "attachments", ref.ID) {
				return false, nil
			}
			attachments[ref.ID] = true
			var count int
			if err := tx.QueryRow(`SELECT count(*) FROM message_attachments link JOIN attachments a ON a.id=link.attachment_id WHERE link.message_id=? AND a.id=? AND a.name=? AND a.media_type=?`, m.ID, ref.ID, ref.Name, ref.MediaType).Scan(&count); err != nil {
				return false, err
			}
			if count < 1 {
				return false, nil
			}
			if ref.InlineText != nil {
				expected, err := poAttachmentText(tx, m.ID, ref.ID, poAttachmentTextFileLimit)
				if err != nil {
					return false, err
				}
				if expected == nil && m.ID == receipt && j.Kind == "review" {
					bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: j.Task})
					if err != nil {
						return false, err
					}
					if bound && current {
						expected, err = stalledReceiptInlineText(tx, receipt, ref.ID, stalledReceiptFileBytes)
						if err != nil {
							return false, err
						}
					}
				}
				if expected == nil || *expected != *ref.InlineText {
					return false, nil
				}
			}
		}
	}
	return seen[receipt] && seen[input], nil
}

func (s *Service) rehomeIndependentReviews(tx *sql.Tx, project string) error {
	rows, err := querySlice(tx, `SELECT j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),j.source_id,j.kind,j.status,j.request FROM jobs j JOIN persistent_workspace_jobs own ON own.job_id=j.id WHERE (?='' OR j.project_id=?) AND j.status='pending' AND j.kind IN ('review','po_followup') AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM independent_review_workspaces x WHERE x.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM po_review_batch_members b WHERE b.member_id=j.id) AND NOT EXISTS(SELECT 1 FROM jobs running WHERE running.agent_id=j.agent_id AND running.status IN ('submitted','running')) ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		digest := sha256.Sum256([]byte(raw.ID))
		if _, e := os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		if err = raw.decodeRequest(); err != nil {
			continue
		}
		j := raw.job
		if j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project || j.Request.TaskID != j.Task || j.Request.Kind != j.Kind || j.Request.Role != "po" {
			continue
		}
		var old, oldPath string
		var count int
		err = tx.QueryRow(`SELECT count(*),COALESCE(min(old.id),''),COALESCE(min(prev.path),'') FROM persistent_workspace_jobs own JOIN persistent_workspace_jobs prev ON prev.project_id=own.project_id AND prev.agent_id=own.agent_id AND prev.path=own.path JOIN jobs old ON old.id=prev.job_id WHERE own.job_id=? AND old.status='uncertain' AND old.task_id<>?`, j.ID, j.Task).Scan(&count, &old, &oldPath)
		if err != nil {
			return err
		}
		if count != 1 {
			continue
		}
		receipt, ok, err := s.independentReviewReceipt(tx, j)
		if err != nil {
			return err
		}
		if !ok || (receipt.parentFence != "" && receipt.parentFence != old) {
			continue
		}
		filtered := make([]runtimeapi.Message, 0, 2)
		for _, m := range j.Request.Context {
			if m.ID == receipt.receipt || m.ID == receipt.input {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) != 2 {
			continue
		}
		if filtered[0].ID == filtered[1].ID {
			continue
		}
		var root string
		if err = tx.QueryRow(`SELECT path FROM persistent_project_workspaces WHERE project_id=?`, j.Project).Scan(&root); err != nil {
			return err
		}
		path := filepath.Join(root, "clean", j.ID)
		if err := pinPOAttachmentText(tx, filtered); err != nil {
			return err
		}
		j.Request.Context = filtered
		j.Request.Workspace = path
		j.Request.Instructions = "Review only the supplied authorized worker assignment and its exact receipt. Preserve existing stops, holds, approval and uncertainty boundaries; do not dispatch, create staff or replay previous work."
		preview, e := isolatedIntakePreviewOffered(tx, receipt.work)
		if e != nil {
			return e
		}
		if preview {
			j.Request.Instructions += " If accepting this receipt, nominate only the approved previewable images to show the operator. In attachments, copy the exact managed path, name and media type from the receipt for each selected view. Do not nominate source data, text documents, unaccepted alternatives, or unrelated files. If none qualify, state what visual evidence is missing."
		}
		if receipt.parentFence != "" {
			j.Request.Instructions += " The parent remains fenced. Return only an exact receipt acceptance and report if justified, optional receipt progress, or text explaining why the receipt cannot be accepted."
		}
		if j.Kind == "po_followup" {
			j.Request.Instructions += " Return accept_result followed by report for that exact receipt, optionally report_progress; do not substitute a text-only answer."
		}
		j.Request.IndependentReviewIsolation = true
		j.Request.BlockedParentReceiptReview = receipt.parentFence != ""
		j.Request.ModelSelection = false
		j.Request.ReferenceSelection = false
		j.Request.CleanWorkspaceSelection = false
		j.Request.TechnicalHoldSelection = false
		j.Request.AllowTechnicalHoldResolution = false
		j.Request.InitialProjectPlan = false
		j.Request.ReplanPlanRows = nil
		j.Request.ArtifactRecovery = false
		j.Request.POCoordination = false
		j.Request.ChildReceiptOnly = j.Kind == "po_followup"
		// Validate the exact reduced message/attachment grant before changing
		// custody. The transaction rolls back entirely if a later step fails.
		if _, e := tx.Exec(`SAVEPOINT independent_review_rehome`); e != nil {
			return e
		}
		payload, e := json.Marshal(j.Request)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO independent_review_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,source_id,work_job_id,work_source_id) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, j.ID, old, oldPath, j.Project, j.Agent, receipt.parent, j.Task, receipt.receipt, j.Source, receipt.work, receipt.input); e != nil {
			return e
		}
		if receipt.parentFence != "" {
			if _, e = tx.Exec(`INSERT INTO independent_blocked_parent_reviews(job_id) VALUES(?)`, j.ID); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(`INSERT INTO po_review_batch_exclusions(member_id) VALUES(?) ON CONFLICT DO NOTHING`, j.ID); e != nil {
			return e
		}
		// Do not introduce historical worker-workspace aliases at first claim.
		// Only the exact managed attachment references above may be used.
		if _, e = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`, j.ID, j.Project, j.Agent, path, "pending:"+newID()); e != nil {
			return e
		}
		valid, e := s.validIndependentReview(tx, j)
		if e != nil {
			return e
		}
		if !valid {
			if _, e = tx.Exec(`ROLLBACK TO independent_review_rehome`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE independent_review_rehome`); e != nil {
				return e
			}
			continue
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND status='pending'`, payload, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`RELEASE independent_review_rehome`); e != nil {
			return e
		}
	}
	return nil
}
