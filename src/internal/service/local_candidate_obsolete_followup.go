package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
)

func localCandidateAcceptedReview(tx *sql.Tx, j job, settled bool) (bool, error) {
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM independent_review_workspaces c
		JOIN local_candidate_intents i ON i.worker_job_id=c.work_job_id AND i.uncertain_job_id=c.uncertain_job_id
		JOIN jobs review ON review.id=c.job_id AND review.kind='review' AND ((? AND review.status='completed') OR (NOT ? AND review.status IN ('pending','submitted','running')))
		JOIN accepted_task_reports accepted ON accepted.job_id=review.id AND accepted.task_id=review.task_id
		WHERE review.id=? AND review.task_id=? AND review.project_id=?)`, settled, settled, j.ID, j.Task, j.Project).Scan(&pending)
	return pending, err
}

func (s *Service) settleObsoleteLocalCandidateFollowups(tx *sql.Tx, project string) error {
	// This is an outcome wake for a finished candidate, not an ordinary
	// planning turn. Keep the original reservation, request and receipt.
	ids, err := querySlice(tx, `SELECT stale.id FROM jobs stale
		WHERE stale.kind='po_followup' AND stale.status='pending' AND stale.result IS NULL AND COALESCE(stale.diagnostic,'')=''
		AND (?='' OR stale.project_id=?)
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=stale.id)
		AND NOT EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=stale.id)
		AND NOT EXISTS(SELECT 1 FROM clean_workspace_jobs c WHERE c.job_id=stale.id)
		AND NOT EXISTS(SELECT 1 FROM independent_po_continuation_workspaces c WHERE c.job_id=stale.id)
		AND NOT EXISTS(SELECT 1 FROM message_replies m WHERE m.parent_id=stale.source_id)
		AND EXISTS(
		 SELECT 1 FROM local_candidate_intents i
		 JOIN jobs assignment ON assignment.id=i.assignment_job_id AND assignment.task_id=stale.task_id
		 JOIN tasks parent ON parent.id=assignment.task_id AND parent.status='completed' AND parent.owner_id=i.po_id
		 JOIN jobs work ON work.id=i.worker_job_id AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
		 JOIN accepted_task_reports child ON child.task_id=work.task_id
		 JOIN independent_review_workspaces isolated ON isolated.job_id=child.job_id AND isolated.work_job_id=work.id
		   AND isolated.uncertain_job_id=i.uncertain_job_id AND isolated.parent_task_id=parent.id
		 JOIN accepted_task_reports summary ON summary.task_id=parent.id AND summary.job_id=child.job_id
		 JOIN jobs relay ON relay.source_id=summary.message_id AND relay.task_id=parent.id AND relay.kind='project_report'
		   AND relay.status='completed' AND COALESCE(relay.diagnostic,'')=''
		 JOIN project_report_deliveries sent ON sent.relay_job_id=relay.id
		 JOIN messages visible ON visible.id=sent.message_id AND visible.sender='root' AND visible.recipient='operator'
		   AND visible.room_id='dm:operator:root'
		 JOIN po_followups follow ON follow.source_id=stale.source_id AND follow.trigger_id=assignment.id
		   AND follow.phase='assigned' AND follow.ordinal=1 AND follow.assignment_id=assignment.source_id
		 JOIN po_parent_outcome_events outcome ON outcome.job_id=child.job_id AND outcome.parent_task_id=parent.id
		   AND outcome.child_task_id=work.task_id AND outcome.delivered_source_id=stale.source_id
		 WHERE i.project_id=stale.project_id AND i.po_id=stale.agent_id
		  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (parent.id,work.task_id) AND h.status='active')
		  AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (parent.id,work.task_id) AND a.status='pending')
		  AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.task_id IN (parent.id,work.task_id) AND j.id<>stale.id
		    AND j.status IN ('pending','submitted','running','uncertain'))
		)`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, project, project)
	if err != nil {
		return err
	}
	for _, id := range ids {
		digest := sha256.Sum256([]byte(id))
		if _, e := os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		if _, err = tx.Exec(`UPDATE jobs SET status='completed',
			diagnostic='Superseded before start by the delivered local candidate outcome.'
			WHERE id=? AND status='pending'`, id); err != nil {
			return err
		}
	}
	return nil
}
