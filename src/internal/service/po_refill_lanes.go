package service

import (
	"database/sql"
	"errors"
	"strings"
)

// refillFreedLane recognizes a completed accepted worker whose own lane is
// idle while another child still runs. It creates no authority to dispatch;
// the ordinary parent planning turn remains subject to all existing checks.
func (s *Service) refillFreedLane(tx *sql.Tx, parent, project, po string) (bool, error) {
	var direct bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_root_assignments WHERE task_id=?)`, parent).Scan(&direct); err != nil {
		return false, err
	}
	if direct {
		current, err := projectPlanCurrent(tx, job{Task: parent, Project: project, Agent: po})
		if err != nil || !current {
			return false, err
		}
	}
	capacity, configured := s.opts.Concurrency, false
	var configuredCapacity int
	err := tx.QueryRow(`SELECT capacity FROM concurrency_settings WHERE id=1`).Scan(&configuredCapacity)
	if err == nil {
		capacity, configured = configuredCapacity, true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var active, workers int
	err = tx.QueryRow(`SELECT count(*),COALESCE(sum(CASE WHEN a.role NOT IN ('root','po') THEN 1 ELSE 0 END),0) FROM jobs j JOIN agents a ON a.id=j.agent_id WHERE j.status IN ('submitted','running') AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)`).Scan(&active, &workers)
	if err != nil {
		return false, err
	}
	if active >= capacity || (configured && capacity > s.opts.Concurrency && workers >= capacity-1) {
		return false, nil
	}
	// The scheduler's existing predicate is the authority for whether an
	// already queued job can fill this worker lane. Zero here is conservative
	// for quota: it may suppress a wake, never bypass a quota fence.
	ready := strings.Replace(pendingClaimPredicate, "?=0", "0=0", 1)
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_parent_outcome_events e JOIN jobs review ON review.id=e.job_id AND review.project_id=? AND review.agent_id=? AND review.kind IN ('review','po_followup') AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
		JOIN accepted_task_reports accepted ON accepted.job_id=review.id AND accepted.task_id=e.child_task_id
		LEFT JOIN po_followups followup ON followup.source_id=review.source_id
		JOIN messages receipt ON receipt.id=CASE WHEN review.kind='review' THEN review.source_id ELSE followup.review_id END AND receipt.task_id=e.child_task_id AND receipt.project_id=review.project_id AND receipt.recipient=review.agent_id AND receipt.role='worker'
		JOIN agents worker ON worker.id=receipt.sender AND worker.project_id=review.project_id AND worker.role='worker'
		JOIN jobs work ON work.task_id=e.child_task_id AND work.project_id=review.project_id AND work.agent_id=worker.id AND work.kind='work' AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
		WHERE e.parent_task_id=? AND e.delivered_source_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id=worker.id) OR (r.kind='task' AND r.id=e.child_task_id) OR (r.kind='job' AND r.id IN (review.id,work.id)))
		AND NOT EXISTS(SELECT 1 FROM one_shot_workers once WHERE once.agent_id=worker.id)
		AND NOT EXISTS(SELECT 1 FROM agent_model_providers b WHERE b.agent_id=worker.id AND NOT EXISTS(SELECT 1 FROM local_model_providers lp WHERE lp.id=b.provider AND lp.enabled=1 AND lp.port=b.port))
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=worker.id AND other.status IN ('submitted','running','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults fault WHERE fault.project_id=worker.project_id AND fault.agent_id=worker.id)
		AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.agent_id=worker.id AND j.kind='work' AND j.next_at<=? AND `+ready+`)
		AND EXISTS(SELECT 1 FROM po_work_items sibling JOIN jobs running ON running.task_id=sibling.child_task_id AND running.kind='work' AND running.status IN ('submitted','running') AND running.agent_id<>worker.id WHERE sibling.parent_task_id=e.parent_task_id))`, project, po, parent, now()).Scan(&eligible)
	return eligible, err
}
