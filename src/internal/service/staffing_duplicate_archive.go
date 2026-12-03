package service

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type staffingWorkerPair struct {
	Canonical string `json:"canonical_id"`
	Duplicate string `json:"duplicate_id"`
}

type staffingArchiveRequest struct {
	ID        string               `json:"id"`
	Canonical string               `json:"canonical_task_id"`
	Duplicate string               `json:"duplicate_task_id"`
	Continue  string               `json:"duplicate_continuation_id,omitempty"`
	Hold      string               `json:"duplicate_containment_hold_id,omitempty"`
	Workers   []staffingWorkerPair `json:"workers"`
	Note      string               `json:"note"`
}

type staffingPlan struct {
	task, po, origin, assignment, plan string
}

func (s *Service) archiveDuplicateStaffing(w http.ResponseWriter, r *http.Request) {
	var request staffingArchiveRequest
	if err := requestJSON(w, r, &request); err != nil {
		httpFailure(w, err)
		return
	}
	project := r.PathValue("id")
	request.Note = strings.TrimSpace(request.Note)
	if !projectID.MatchString(project) || !request.valid() {
		httpFailure(w, fmt.Errorf("%w: expected distinct exact staffing parents, worker pairs, request UUID and reason", errInvalid))
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.write(func(tx *sql.Tx) error { return s.recordStaffingArchive(tx, project, request) })
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	respond(w, http.StatusOK, map[string]string{"id": request.ID, "project_id": project, "canonical_task_id": request.Canonical, "duplicate_task_id": request.Duplicate, "status": "archived"})
}

func (r staffingArchiveRequest) valid() bool {
	if !continuationID.MatchString(r.ID) || !continuationID.MatchString(r.Canonical) || !continuationID.MatchString(r.Duplicate) ||
		r.Canonical == r.Duplicate || (r.Continue != "" && !continuationID.MatchString(r.Continue)) ||
		(r.Hold != "" && !continuationID.MatchString(r.Hold)) || len(r.Workers) == 0 || len(r.Workers) > 24 ||
		r.Note == "" || len(r.Note) > 4096 || !utf8.ValidString(r.Note) {
		return false
	}
	seen := make(map[string]bool, len(r.Workers)*2)
	for _, p := range r.Workers {
		if !continuationID.MatchString(p.Canonical) || !continuationID.MatchString(p.Duplicate) || p.Canonical == p.Duplicate ||
			seen[p.Canonical] || seen[p.Duplicate] {
			return false
		}
		seen[p.Canonical], seen[p.Duplicate] = true, true
	}
	return true
}

func staffingArchiveConflict(reason string) error { return fmt.Errorf("%w: %s", errConflict, reason) }

func (s *Service) recordStaffingArchive(tx *sql.Tx, project string, r staffingArchiveRequest) error {
	replay, err := staffingArchiveReplay(tx, project, r)
	if err != nil || replay {
		return err
	}
	canonical, err := loadStaffingPlan(tx, project, r.Canonical)
	if err != nil {
		return err
	}
	duplicate, err := loadStaffingPlan(tx, project, r.Duplicate)
	if err != nil {
		return err
	}
	var quoted bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM message_replies q JOIN messages earlier ON earlier.id=q.parent_id
  JOIN messages later ON later.id=q.message_id AND later.seq>earlier.seq
  WHERE earlier.id=? AND later.id=? AND earlier.sender='operator' AND later.sender='operator'
  AND earlier.recipient='root' AND later.recipient='root' AND earlier.role='operator' AND later.role='operator'
  AND earlier.room_id=? AND later.room_id=earlier.room_id)`, canonical.origin, duplicate.origin, directRoom(operator, root)).Scan(&quoted); err != nil {
		return err
	}
	if canonical.po != duplicate.po || !quoted {
		return staffingArchiveConflict("duplicate assignment must come from the authenticated operator reply to the canonical Root intake")
	}
	if err = s.staffingDuplicateSettled(tx, project, duplicate, r); err != nil {
		return err
	}
	canonicalWorkers, err := staffingPlanWorkers(tx, project, canonical)
	if err != nil {
		return err
	}
	duplicateWorkers, err := staffingPlanWorkers(tx, project, duplicate)
	if err != nil {
		return err
	}
	if len(duplicateWorkers) != len(r.Workers) {
		return staffingArchiveConflict("every worker created by the duplicate plan must have an explicit unused replacement pair")
	}
	for _, pair := range r.Workers {
		if !canonicalWorkers[pair.Canonical] || !duplicateWorkers[pair.Duplicate] || canonicalWorkers[pair.Duplicate] {
			return staffingArchiveConflict("a worker pair is outside the two committed staffing plans")
		}
		if err = staffingWorkerUnused(tx, project, pair.Duplicate, duplicate.task); err != nil {
			return err
		}
	}
	if err = addMessage(tx, r.ID, operator, root, "operator", r.Note, project, r.Duplicate); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO staffing_duplicate_archives
 (request_id,project_id,po_id,canonical_task_id,duplicate_task_id,canonical_plan_id,duplicate_plan_id,continuation_id,containment_hold_id,note,archived_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, r.ID, project, canonical.po, r.Canonical, r.Duplicate, canonical.plan, duplicate.plan,
		nullIfEmpty(r.Continue), nullIfEmpty(r.Hold), r.Note, now()); err != nil {
		return err
	}
	if r.Continue != "" {
		change, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Superseded before first start by duplicate staffing archive.'
   WHERE id=? AND status='pending' AND result IS NULL AND NOT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=jobs.id)`, r.Continue)
		if err != nil {
			return err
		}
		if n, err := change.RowsAffected(); err != nil || n != 1 {
			return staffingArchiveConflict("the duplicate continuation changed before archive")
		}
		if _, err = tx.Exec(`UPDATE job_timing SET settled_at=? WHERE job_id=? AND settled_at IS NULL`, now(), r.Continue); err != nil {
			return err
		}
	}
	add := func(kind, id, replacement string) error {
		if _, err := tx.Exec(`INSERT INTO staffing_duplicate_archive_members VALUES(?,?,?,?)`, r.ID, kind, id, replacement); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO project_team_retired(kind,id,staffing_archive_id) VALUES(?,?,?)`, kind, id, r.ID)
		return err
	}
	if err = add("task", r.Duplicate, r.Canonical); err != nil {
		return err
	}
	for _, p := range r.Workers {
		if err = add("agent", p.Duplicate, p.Canonical); err != nil {
			return err
		}
	}
	if r.Continue != "" {
		if err = add("job", r.Continue, ""); err != nil {
			return err
		}
	}
	return operatorRootNotice(tx, project, r.Duplicate, "Archived the duplicate staffing assignment and the explicitly matched unused worker records. The canonical assignment, original receipts, and existing holds and fences were preserved.")
}

func staffingArchiveReplay(tx *sql.Tx, project string, r staffingArchiveRequest) (bool, error) {
	var priorProject, canonical, duplicate, continuation, hold, note string
	err := tx.QueryRow(`SELECT project_id,canonical_task_id,duplicate_task_id,COALESCE(continuation_id,''),COALESCE(containment_hold_id,''),note
  FROM staffing_duplicate_archives WHERE request_id=?`, r.ID).Scan(&priorProject, &canonical, &duplicate, &continuation, &hold, &note)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if project != priorProject || r.Canonical != canonical || r.Duplicate != duplicate || r.Continue != continuation || r.Hold != hold || r.Note != note {
		return false, staffingArchiveConflict("archive request ID was already used with different scope")
	}
	var count int
	if err = tx.QueryRow(`SELECT count(*) FROM staffing_duplicate_archive_members WHERE request_id=? AND kind='agent'`, r.ID).Scan(&count); err != nil {
		return false, err
	}
	if count != len(r.Workers) {
		return false, staffingArchiveConflict("archive request worker pairs changed")
	}
	for _, p := range r.Workers {
		err = tx.QueryRow(`SELECT count(*) FROM staffing_duplicate_archive_members WHERE request_id=? AND kind='agent' AND id=? AND canonical_id=?`,
			r.ID, p.Duplicate, p.Canonical).Scan(&count)
		if err != nil {
			return false, err
		}
		if count != 1 {
			return false, staffingArchiveConflict("archive request worker pairs changed")
		}
	}
	return true, nil
}

func loadStaffingPlan(tx *sql.Tx, project, task string) (p staffingPlan, err error) {
	p.task = task
	err = tx.QueryRow(`SELECT d.po_id,d.origin_id,d.assignment_id,plan.id
 FROM direct_root_assignments d
 JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
 JOIN agents owner ON owner.id=d.po_id AND owner.project_id=p.id AND owner.role='po'
 JOIN tasks t ON t.id=d.task_id AND t.project_id=p.id AND t.owner_id=d.po_id AND t.status IN ('assigned','blocked')
 JOIN task_origins o ON o.task_id=t.id AND o.message_id=d.origin_id
 JOIN jobs root_job ON root_job.id=d.root_job_id AND root_job.source_id=d.origin_id AND root_job.agent_id='root'
  AND root_job.kind='operator_message' AND root_job.status='completed' AND root_job.result IS NOT NULL AND COALESCE(root_job.diagnostic,'')=''
 JOIN messages input ON input.id=d.assignment_id AND input.project_id=p.id AND input.task_id=t.id
  AND input.sender='root' AND input.recipient=d.po_id AND input.role='root' AND input.room_id=('dm:'||d.po_id||':root')
 JOIN jobs plan ON plan.source_id=d.assignment_id AND plan.task_id=t.id AND plan.project_id=p.id AND plan.agent_id=d.po_id
  AND plan.kind='assignment' AND plan.status='completed' AND plan.result IS NOT NULL AND COALESCE(plan.diagnostic,'')=''
 JOIN po_assignment_plans admission ON admission.job_id=plan.id AND admission.parent_task_id=t.id AND admission.project_id=p.id
 WHERE d.task_id=? AND d.project_id=?
 AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
 AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=d.po_id)
  OR (r.kind='job' AND r.id IN (root_job.id,plan.id)))`, task, project).Scan(&p.po, &p.origin, &p.assignment, &p.plan)
	if errors.Is(err, sql.ErrNoRows) {
		err = staffingArchiveConflict("both exact current direct staffing assignments must have committed plans")
	}
	return
}

func staffingPlanWorkers(tx *sql.Tx, project string, p staffingPlan) (map[string]bool, error) {
	var payload []byte
	if err := tx.QueryRow(`SELECT result FROM jobs WHERE id=?`, p.plan).Scan(&payload); err != nil {
		return nil, err
	}
	result, err := decodePersistedResult(payload)
	if err != nil {
		return nil, err
	}
	workers := map[string]bool{}
	for i, action := range result.Actions {
		if action.Type != "create_worker" {
			continue
		}
		hash, err := planActionFingerprint(action)
		if err != nil {
			return nil, err
		}
		ids, err := querySlice(tx, `SELECT a.id FROM po_assignment_plan_rows row JOIN agents a ON a.name=? AND a.project_id=? AND a.role='worker'
   WHERE row.plan_job_id=? AND row.source_index=? AND row.action_sha256=? AND row.status='applied' AND row.child_task_id IS NULL
   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)`,
			func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err }, action.Title, project, p.plan, i, hash)
		if err != nil {
			return nil, err
		}
		if len(ids) != 1 || workers[ids[0]] {
			return nil, staffingArchiveConflict("a committed worker creation does not identify a unique current worker")
		}
		workers[ids[0]] = true
	}
	return workers, nil
}

func (s *Service) staffingDuplicateSettled(tx *sql.Tx, project string, p staffingPlan, r staffingArchiveRequest) error {
	var unsafe, activeHold, provenHold, busy bool
	err := tx.QueryRow(`SELECT
 EXISTS(SELECT 1 FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id
   WHERE i.parent_task_id=? AND (child.status<>'completed' OR NOT EXISTS(
    SELECT 1 FROM accepted_task_reports receipt JOIN jobs reviewed ON reviewed.id=receipt.job_id
      AND reviewed.status='completed' AND reviewed.result IS NOT NULL AND COALESCE(reviewed.diagnostic,'')=''
    WHERE receipt.task_id=child.id)))
 OR EXISTS(SELECT 1 FROM approvals a WHERE a.status='pending' AND (a.task_id=? OR
    a.task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?)))
 OR EXISTS(SELECT 1 FROM po_work_dependencies d JOIN po_work_items i ON i.child_task_id=d.prerequisite_task_id
   JOIN po_work_items dependent ON dependent.child_task_id=d.child_task_id
   WHERE i.parent_task_id=? AND dependent.parent_task_id<>i.parent_task_id)
 OR EXISTS(SELECT 1 FROM project_tracked_issue_work x JOIN po_work_items i ON i.child_task_id=x.child_task_id WHERE i.parent_task_id=?)
 OR EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=?)
 OR EXISTS(SELECT 1 FROM task_holds h JOIN po_work_items i ON i.child_task_id=h.task_id WHERE i.parent_task_id=? AND h.status='active'),
 EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=? AND h.status='active'),
 EXISTS(SELECT 1 FROM task_holds h JOIN task_local_holds local ON local.job_id=h.job_id
  JOIN jobs holder ON holder.id=h.job_id AND holder.agent_id=h.po_id AND holder.project_id=h.project_id
   AND holder.task_id=h.task_id AND holder.kind='po_continue' AND holder.status='completed' AND holder.result IS NOT NULL
   AND COALESCE(holder.diagnostic,'')=''
  JOIN messages operator_note ON operator_note.id=holder.source_id AND operator_note.sender='operator' AND operator_note.role='operator'
   AND operator_note.recipient=h.po_id AND operator_note.project_id=h.project_id AND operator_note.task_id=h.task_id
   AND operator_note.room_id=?
  WHERE h.job_id=? AND h.task_id=? AND h.po_id=? AND h.project_id=? AND h.assignment_id=? AND h.status='active'
   AND NOT EXISTS(SELECT 1 FROM task_holds other WHERE other.task_id=h.task_id AND other.status='active' AND other.job_id<>h.job_id)),
 EXISTS(SELECT 1 FROM jobs j WHERE (j.task_id=? OR j.task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?))
    AND j.status IN ('pending','submitted','running','uncertain') AND j.id<>?)`,
		p.task, p.task, p.task, p.task, p.task, p.task, p.task, p.task, directRoom(operator, p.po), r.Hold, p.task, p.po, project, p.assignment, p.task, p.task, r.Continue).
		Scan(&unsafe, &activeHold, &provenHold, &busy)
	if err != nil {
		return err
	}
	if unsafe {
		return staffingArchiveConflict("a duplicate child is unaccepted, dependent outside the assignment, held, awaiting approval, or bound to tracked work")
	}
	if activeHold != provenHold || (r.Hold != "") != provenHold {
		return staffingArchiveConflict("an exact operator-originated PO containment hold is required before archiving a held duplicate")
	}
	if busy {
		return staffingArchiveConflict("the duplicate assignment or a child still has pending, active or uncertain work")
	}
	if r.Continue != "" {
		return s.verifyUnstartedStaffingContinuation(tx, project, p, r.Continue)
	}
	return nil
}

func (s *Service) verifyUnstartedStaffingContinuation(tx *sql.Tx, project string, p staffingPlan, id string) error {
	var valid bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j
 JOIN job_timing timing ON timing.job_id=j.id AND timing.settled_at IS NULL
 JOIN po_followups f ON f.source_id=j.source_id AND f.assignment_id=? AND f.ordinal=1 AND f.phase='assigned'
   AND f.note_id IS NULL AND f.review_id IS NULL
 JOIN messages m ON m.id=j.source_id AND m.sender='service' AND m.recipient=j.agent_id AND m.role='system'
   AND m.task_id=j.task_id AND m.project_id=j.project_id AND m.room_id=?
 WHERE j.id=? AND j.task_id=? AND j.project_id=? AND j.agent_id=? AND j.kind='po_followup'
   AND f.trigger_id=? AND j.status='pending' AND j.result IS NULL AND COALESCE(j.diagnostic,'')=''
   AND EXISTS(SELECT 1 FROM po_parent_outcome_events outcome
    JOIN po_work_items i ON i.child_task_id=outcome.child_task_id AND i.parent_task_id=j.task_id
    JOIN tasks child ON child.id=i.child_task_id AND child.status='completed'
    JOIN accepted_task_reports receipt ON receipt.task_id=child.id AND receipt.job_id=outcome.job_id
    JOIN jobs review ON review.id=receipt.job_id AND review.status='completed' AND review.result IS NOT NULL
    WHERE outcome.parent_task_id=j.task_id AND outcome.delivered_source_id=j.source_id)
   AND NOT EXISTS(SELECT 1 FROM po_parent_outcome_events unrelated WHERE unrelated.delivered_source_id=j.source_id AND
    (unrelated.parent_task_id<>j.task_id OR NOT EXISTS(SELECT 1 FROM accepted_task_reports receipt
      WHERE receipt.task_id=unrelated.child_task_id AND receipt.job_id=unrelated.job_id)))
   AND NOT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM job_scratch WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM project_workspace_jobs WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM clean_workspace_jobs WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM independent_po_continuation_workspaces WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM workspace_receipt_recoveries WHERE job_id=j.id)
   AND NOT EXISTS(SELECT 1 FROM persistent_workspace_jobs binding WHERE binding.job_id=j.id AND NOT EXISTS(
    SELECT 1 FROM persistent_agent_workspaces reservation WHERE reservation.project_id=j.project_id
    AND reservation.agent_id=j.agent_id AND reservation.project_id=binding.project_id
    AND reservation.agent_id=binding.agent_id AND reservation.path=binding.path)))`,
		p.assignment, directRoom("service", p.po), id, p.task, project, p.po, p.plan).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return staffingArchiveConflict("the specific duplicate follow-up is not an unstarted accepted-child continuation")
	}
	journal := filepath.Join(s.dir, "codex", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
	if _, err = os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		return staffingArchiveConflict("the duplicate continuation has a native journal or its custody cannot be verified")
	}
	return nil
}

func staffingWorkerUnused(tx *sql.Tx, project, id, duplicateParent string) error {
	var ownsUnadmittedRow bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_staffing_current owner
		JOIN backlog_snapshot_issues issue ON issue.snapshot_id=owner.snapshot_id AND issue.issue_id=owner.issue_id
		JOIN backlog_snapshots snapshot ON snapshot.id=owner.snapshot_id
		WHERE owner.new_worker_id=? AND snapshot.project_id=? AND issue.child_id IS NULL)`, id, project).Scan(&ownsUnadmittedRow)
	if err != nil {
		return err
	}
	if ownsUnadmittedRow {
		return staffingArchiveConflict("duplicate worker " + id + " is the current owner of an unadmitted snapshot issue")
	}

	var name string
	var used bool
	err = tx.QueryRow(`SELECT a.name,
 EXISTS(SELECT 1 FROM jobs j WHERE j.agent_id=a.id)
 OR EXISTS(SELECT 1 FROM tasks t WHERE t.owner_id=a.id)
 OR EXISTS(SELECT 1 FROM messages m WHERE m.sender=a.id OR m.recipient=a.id)
 OR EXISTS(SELECT 1 FROM message_mentions m WHERE m.agent_id=a.id)
 OR EXISTS(SELECT 1 FROM message_implicit_dispatch m WHERE m.agent_id=a.id)
 OR EXISTS(SELECT 1 FROM one_shot_workers w WHERE w.agent_id=a.id)
 OR EXISTS(SELECT 1 FROM operator_preview_workers w WHERE w.agent_id=a.id)
 OR EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.worker_id=a.id)
 OR EXISTS(SELECT 1 FROM backlog_distinct_scopes i WHERE i.worker_id=a.id)
 OR EXISTS(SELECT 1 FROM backlog_issue_preparations prep WHERE prep.worker_id=a.id)
 OR EXISTS(SELECT 1 FROM persistent_agent_workspaces w WHERE w.agent_id=a.id)
 FROM agents a WHERE a.id=? AND a.project_id=? AND a.role='worker'`, id, project).Scan(&name, &used)
	if err != nil {
		return err
	}
	if used {
		return staffingArchiveConflict("duplicate worker " + id + " has jobs, messages, work custody or an independent scope")
	}
	type savedRow struct {
		payload []byte
		index   int
	}
	rows, err := querySlice(tx, `SELECT j.result,r.source_index FROM po_assignment_plan_rows r
 JOIN po_assignment_plans p ON p.job_id=r.plan_job_id AND p.project_id=?
 JOIN jobs j ON j.id=p.job_id
 WHERE p.parent_task_id<>? AND NOT EXISTS(SELECT 1 FROM project_team_retired a WHERE a.kind='task' AND a.id=p.parent_task_id)
 AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal)`,
		func(row *sql.Rows) (savedRow, error) {
			var r savedRow
			err := row.Scan(&r.payload, &r.index)
			return r, err
		}, project, duplicateParent)
	if err != nil {
		return err
	}
	for _, r := range rows {
		result, err := decodePersistedResult(r.payload)
		if err != nil || r.index < 0 || r.index >= len(result.Actions) {
			return staffingArchiveConflict("another saved plan cannot be verified for worker references")
		}
		action := result.Actions[r.index]
		if (action.Type == "queue_work_item" && (action.Recipient == id || action.Recipient == name)) ||
			((action.Type == "create_worker" || action.Type == "create_one_shot_worker") && action.Title == name) {
			return staffingArchiveConflict("duplicate worker " + id + " has an independent saved plan reference")
		}
	}
	return nil
}
