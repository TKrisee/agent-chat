package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

func (s *Service) Run(ctx context.Context, runner runtimeapi.Runner) error {
	if runner == nil {
		return fmt.Errorf("%w: runner required", errInvalid)
	}
	select {
	case s.run <- struct{}{}:
		defer func() { <-s.run }()
	default:
		return fmt.Errorf("%w: runner already active", errConflict)
	}
	if err := s.ConfigureRuntime(ctx, runner); err != nil {
		return err
	}
	go s.pollUsage(ctx, runner)
	go s.pollModels(ctx)
	tick := time.NewTicker(s.opts.Poll)
	defer tick.Stop()
	if err := s.cleanupCandidateSourceOrphans(); err != nil {
		log.Printf("hydrated source orphan cleanup deferred: %v", err)
	}
	proposalsContext, cancelProposals := context.WithCancel(ctx)
	proposalsDone := make(chan struct{})
	go func() {
		defer close(proposalsDone)
		s.runSupplementalIntakes(proposalsContext)
	}()
	defer func() {
		cancelProposals()
		<-proposalsDone
	}()
	var nextCandidateCleanup time.Time
	startupOutcomesReconciled := false
	active := make(map[string]bool)
	type attempt struct {
		agent string
		err   error
	}
	done := make(chan attempt, max(32, s.opts.Concurrency))
	cleaning := make(chan struct{}, 1)
	// Scratch cleanup may hold an open directory handle. Wait for it before
	// Run returns so Close and relocation cannot race its final operation.
	defer func() { cleaning <- struct{}{}; <-cleaning }()
	defer func() {
		for range len(active) {
			<-done
		}
	}()
	for {
		select {
		case cleaning <- struct{}{}:
			cleanCandidate := time.Now().After(nextCandidateCleanup)
			if cleanCandidate {
				nextCandidateCleanup = time.Now().Add(time.Minute)
			}
			go func() {
				defer func() { <-cleaning }()
				if err := s.cleanupOneScratch(); err != nil {
					log.Printf("scratch cleanup deferred: %v", err)
				}
				if cleanCandidate {
					if err := s.cleanupOneCandidateSource(); err != nil {
						log.Printf("hydrated source cleanup deferred: %v", err)
					}
				}
			}()
		default:
		}
		for ctx.Err() == nil {
			s.startMu.Lock()
			if !startupOutcomesReconciled {
				// Managed setup becomes ready asynchronously. Leave durable outcomes
				// untouched until the normal queue loop can admit their wake.
				if s.updateDrain != nil || !s.runtimeReady() {
					s.startMu.Unlock()
					break
				}
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					s.startMu.Unlock()
					return err
				}
				startupOutcomesReconciled = true
			}
			settings, err := s.concurrency()
			if err != nil {
				s.startMu.Unlock()
				return err
			}
			if len(active) >= settings.Capacity {
				s.startMu.Unlock()
				break
			}
			workersActive := 0
			for _, control := range active {
				if !control {
					workersActive++
				}
			}
			controlOnly := settings.Configured && settings.Capacity > settings.DefaultCapacity && workersActive >= settings.Capacity-1
			j, err := s.claimLockedMode(active, controlOnly)
			if err == nil && j != nil {
				s.runningJobs++
			}
			s.startMu.Unlock()
			if err != nil {
				return err
			}
			if j == nil {
				break
			}
			active[j.Agent] = j.Request.Role == "root" || j.Request.Role == "po"
			runCtx := ctx
			release := func() {}
			if j.Status == "pending" {
				runCtx, release = s.registerRun(ctx, *j)
			}
			go func() {
				err := s.runJob(runCtx, runner, *j)
				release()
				s.startMu.Lock()
				s.runningJobs--
				if s.updateDrain != nil && s.runningJobs == 0 && !s.updateDrainReady {
					close(s.updateDrain)
					s.updateDrainReady = true
				}
				s.startMu.Unlock()
				done <- attempt{j.Agent, err}
			}()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-s.kick:
		case result := <-done:
			delete(active, result.agent)
			if result.err != nil {
				log.Printf("job for %s: %v", result.agent, result.err)
			}
		}
	}
}

func (s *Service) claim(active map[string]bool) (*job, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return s.claimLocked(active)
}

// pendingClaimPredicate uses job alias j and one paused boolean parameter.
const pendingClaimPredicate = `j.status='pending' AND (j.kind<>'work' OR NOT (` + lateSnapshotScopeDeferred + ` OR ` + lateSuccessorScopeDeferred + `)) AND ((?=0 AND NOT EXISTS (SELECT 1 FROM agent_model_providers route WHERE route.agent_id=j.agent_id)) OR EXISTS (SELECT 1 FROM agent_model_providers route WHERE route.agent_id=j.agent_id AND route.provider LIKE 'local:%')) AND (j.kind<>'po_direct_receipt' OR NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=j.agent_id AND other.id<>j.id AND other.status IN ('submitted','running'))) AND NOT EXISTS(SELECT 1 FROM fenced_po_direct_receipts d JOIN jobs reply ON reply.id=d.job_id WHERE d.original_job_id=j.id AND (reply.status IN ('submitted','running') OR (reply.status='pending' AND EXISTS(SELECT 1 FROM jobs fence JOIN persistent_workspace_jobs old ON old.job_id=fence.id JOIN persistent_workspace_jobs own ON own.job_id=d.original_job_id AND own.project_id=old.project_id AND own.agent_id=old.agent_id AND own.path=old.path WHERE fence.id=d.fence_job_id AND fence.status='uncertain')))) AND NOT EXISTS
			        (SELECT 1 FROM technical_hold_noop_assessments n JOIN jobs other ON other.agent_id=j.agent_id AND other.id<>j.id AND other.status='uncertain' AND NOT ` + localHoldReadOnlyJob + ` WHERE n.source_id=j.source_id) AND NOT EXISTS
			        (SELECT 1 FROM projects p WHERE p.id=j.project_id AND p.stopped=1) AND
			        NOT EXISTS(SELECT 1 FROM project_goals goal JOIN backlog_snapshots b ON b.project_id=goal.project_id
			            WHERE goal.project_id=j.project_id AND goal.status='paused' AND (
			                b.parent_id=j.task_id OR EXISTS(SELECT 1 FROM backlog_bound_children i WHERE i.snapshot_id=b.id AND i.child_id=j.task_id)
			                OR EXISTS(SELECT 1 FROM backlog_plan_turns turn WHERE turn.snapshot_id=b.id AND turn.source_id=j.source_id))) AND
					(j.kind NOT IN ('po_plan_row_decision','po_plan_row_answer') OR NOT (` + planRowDecisionDeferred + `)) AND
			        COALESCE(j.diagnostic,'') NOT IN ('Persistent workspace requires inspection before launch.','Clean workspace requires inspection before launch.','Independent review requires inspection before launch.','Isolated assignment requires inspection before launch.') AND
			        NOT EXISTS (SELECT 1 FROM persistent_workspace_jobs pw WHERE pw.job_id=j.id AND (EXISTS(SELECT 1 FROM persistent_workspace_faults f WHERE f.project_id=pw.project_id AND f.agent_id=pw.agent_id) OR EXISTS(SELECT 1 FROM persistent_workspace_jobs other JOIN jobs x ON x.id=other.job_id WHERE other.project_id=pw.project_id AND other.agent_id=pw.agent_id AND x.id!=j.id AND x.status IN ('submitted','running','uncertain')))) AND
			        NOT EXISTS (SELECT 1 FROM clean_workspace_jobs cw WHERE cw.job_id=j.id AND cw.blocked=1) AND
			        NOT EXISTS(SELECT 1 FROM backlog_stall_preparation_rows r JOIN backlog_snapshots b ON b.id=r.snapshot_id
			         WHERE r.child_id=j.task_id AND (b.status<>'planning' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (b.parent_id,r.child_id) AND h.status='active')
			         OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (b.parent_id,r.child_id) AND a.status='pending')
			         OR EXISTS(SELECT 1 FROM project_goals goal WHERE goal.project_id=b.project_id AND goal.status<>'active'))) AND
			        (j.kind!='work' OR EXISTS(SELECT 1 FROM jobs replan_worker WHERE replan_worker.id=j.id AND ` + replanChildReady + `)) AND
			        (j.kind!='po_followup' OR ` + currentReplanParentWake + `) AND
				        (j.kind!='po_followup' OR NOT EXISTS(SELECT 1 FROM po_uncertain_job_rebuilt recovered WHERE recovered.job_id=j.id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=j.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=j.task_id AND a.status='pending')))) AND
			        NOT EXISTS (SELECT 1 FROM agent_model_providers b WHERE b.agent_id=j.agent_id AND NOT EXISTS (SELECT 1 FROM local_model_providers lp WHERE lp.id=b.provider AND lp.enabled=1 AND lp.port=b.port)) AND
			        (j.kind!='assignment' OR NOT EXISTS(SELECT 1 FROM direct_root_assignments d WHERE d.task_id=j.task_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=d.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=d.task_id AND a.status='pending')))) AND
			        (j.kind!='work' OR NOT EXISTS(SELECT 1 FROM direct_root_children c WHERE c.job_id=j.id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=c.parent_task_id AND h.status='active') OR ` + childPendingApproval + ` OR ` + directChildLocalGate + `))) AND
			        (j.kind!='po_evidence' OR EXISTS (SELECT 1 FROM projects p WHERE p.id=j.project_id AND p.po_id=j.agent_id)) AND
			        NOT EXISTS(SELECT 1 FROM fenced_po_evidence e JOIN jobs active ON active.agent_id=j.agent_id AND active.id<>j.id
			          AND active.status IN ('submitted','running') WHERE e.job_id=j.id) AND
			        (j.kind!='po_uncertain_evidence' OR EXISTS (SELECT 1 FROM uncertain_evidence_reviews e JOIN projects p ON p.id=j.project_id AND p.po_id=e.po_id AND p.po_id=j.agent_id AND p.stopped=0 JOIN root_evidence_handoffs eh ON eh.message_id=e.evidence_id AND eh.project_id=p.id JOIN messages em ON em.id=eh.message_id AND em.project_id=p.id AND em.sender='root' AND em.role='root' AND em.recipient=p.po_id AND em.room_id=('dm:'||CASE WHEN 'root'<p.po_id THEN 'root:'||p.po_id ELSE p.po_id||':root' END) JOIN messages origin ON origin.id=eh.source_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root' JOIN tasks t ON t.id=e.parent_task_id AND t.id=j.task_id AND t.status='blocked' AND t.owner_id=e.po_id JOIN task_holds h ON h.job_id=e.hold_job_id AND h.task_id=t.id AND h.status='active' JOIN po_work_items i ON i.parent_task_id=t.id AND i.child_task_id=e.child_task_id JOIN tasks c ON c.id=i.child_task_id AND c.status='blocked' JOIN jobs w ON w.id=e.work_job_id AND w.task_id=c.id AND w.agent_id=c.owner_id AND w.kind='work' AND w.status='uncertain' WHERE e.source_id=j.source_id AND e.assessment_id IS NULL AND (SELECT count(*) FROM task_holds WHERE task_id=t.id AND status='active')=1 AND NOT EXISTS(SELECT 1 FROM task_holds WHERE task_id=c.id AND status='active') AND NOT EXISTS(SELECT 1 FROM approvals WHERE task_id IN (t.id,c.id) AND status='pending') AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=t.id AND x.id<>j.id AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.id<>w.id AND x.status IN ('pending','submitted','running','uncertain')))) AND
			        (j.kind!='po_hold_investigation' OR EXISTS (SELECT 1 FROM local_hold_investigations i JOIN task_holds h ON h.job_id=i.hold_job_id AND h.status='active' JOIN tasks t ON t.id=h.task_id AND t.status='blocked' AND t.owner_id=h.po_id JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id WHERE i.source_id=j.source_id AND h.task_id=j.task_id AND h.project_id=j.project_id AND h.po_id=j.agent_id AND i.assessment_id IS NULL AND NOT EXISTS (SELECT 1 FROM approvals ap WHERE ap.task_id=h.task_id AND ap.status='pending') AND NOT EXISTS (SELECT 1 FROM jobs other WHERE other.task_id=h.task_id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain') AND NOT ` + localHoldReadOnlyUncertain + `)) OR EXISTS(SELECT 1 FROM po_technical_hold_reviews x WHERE x.source_id=j.source_id)) AND
			        NOT EXISTS(SELECT 1 FROM po_technical_hold_reviews x WHERE x.source_id=j.source_id AND (EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=j.task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=j.task_id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain') AND NOT ` + localHoldReadOnlyUncertain + `) OR EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=j.agent_id AND other.status='uncertain' AND NOT ` + localHoldReadOnlyJob + `))) AND
			        (j.kind!='root_backlog' OR (EXISTS (SELECT 1 FROM eligible_root_backlog_wakes w WHERE w.source_id=j.source_id AND w.project_id=j.project_id AND w.parent_task_id=j.task_id) AND NOT EXISTS(SELECT 1` + owningBacklogPlan + ` AND b.project_id=j.project_id))) AND
			        NOT EXISTS (SELECT 1 FROM independent_parent_wakes w WHERE w.wake_source_id=j.source_id AND (EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=w.project_id AND g.status='paused') OR (w.outcome='po' AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=w.target_task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=w.target_task_id AND ap.status='pending'))))) AND
			        (j.kind NOT IN ('root_coordination','po_coordination') OR NOT EXISTS (SELECT 1 FROM po_coordination_requests cr WHERE (cr.source_id=j.source_id OR cr.response_id=j.source_id) AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=cr.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=cr.task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=cr.project_id AND g.status='paused')))) AND
			        (j.kind!='po_followup' OR NOT EXISTS (SELECT 1 FROM po_child_receipt_corrections c JOIN jobs first ON first.id=c.review_job_id AND first.kind='po_followup' WHERE c.source_id=j.source_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (c.task_id,c.parent_task_id) AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id IN (c.task_id,c.parent_task_id) AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=j.project_id AND g.status='paused')))) AND
			        (j.kind!='po_followup' OR NOT EXISTS (SELECT 1 FROM (SELECT source_id,task_id FROM po_parent_attachment_corrections UNION ALL SELECT source_id,task_id FROM po_parent_attachment_second_corrections) pc WHERE pc.source_id=j.source_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=pc.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=pc.task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=j.project_id AND g.status='paused') OR EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=pc.task_id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain'))))) AND
			        NOT EXISTS(SELECT 1 FROM po_plan_retirement_corrections c WHERE c.source_id=j.source_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=c.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=c.task_id AND a.status='pending') OR EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=c.task_id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain') AND NOT ` + localHoldReadOnlyUncertain + `) OR EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=j.agent_id AND other.status='uncertain' AND NOT ` + localHoldReadOnlyJob + `) OR EXISTS(SELECT 1 FROM po_work_items i JOIN jobs other ON other.task_id=i.child_task_id WHERE i.parent_task_id=c.task_id AND other.status IN ('submitted','running','uncertain') AND NOT ` + localHoldReadOnlyUncertain + `))) AND
				        NOT EXISTS (SELECT 1 FROM po_independent_outcome_wakes o WHERE o.source_id=j.source_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=o.parent_task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=o.parent_task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=j.project_id AND g.status='paused'))) AND
			        (j.kind!='work' OR NOT EXISTS (SELECT 1 FROM po_coordination_children cc JOIN po_coordination_requests cr ON cr.response_id=cc.response_id WHERE cc.job_id=j.id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=cr.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=cr.task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=cr.project_id AND g.status='paused')))) AND
			        (j.kind!='work' OR NOT EXISTS (SELECT 1 FROM po_work_dependencies d JOIN tasks prerequisite ON prerequisite.id=d.prerequisite_task_id WHERE d.child_task_id=j.task_id AND prerequisite.status!='completed')) AND
			        (j.kind!='work' OR NOT EXISTS(SELECT 1 FROM backlog_bound_children bi JOIN backlog_snapshots b ON b.id=bi.snapshot_id WHERE bi.child_id=j.task_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=b.parent_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=b.parent_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=b.project_id AND g.status='paused')))) AND
				        (j.kind!='work' OR NOT EXISTS (SELECT 1 FROM jobs lane WHERE lane.agent_id=j.agent_id AND lane.kind='work' AND lane.id!=j.id AND
				         (lane.status IN ('submitted','running','uncertain') OR (lane.status='pending' AND lane.rowid<j.rowid AND NOT (` + lateSnapshotEarlierWorkDeferred + ` OR ` + lateSuccessorEarlierWorkDeferred + `)
				          AND EXISTS(SELECT 1 FROM jobs replan_worker WHERE replan_worker.id=lane.id AND ` + replanChildReady + `)
				          AND NOT EXISTS (SELECT 1 FROM po_work_dependencies d JOIN tasks prerequisite ON prerequisite.id=d.prerequisite_task_id WHERE d.child_task_id=lane.task_id AND prerequisite.status!='completed') AND NOT EXISTS (SELECT 1 FROM backlog_bound_children bi JOIN backlog_snapshots b ON b.id=bi.snapshot_id WHERE bi.child_id=lane.task_id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=b.parent_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=b.parent_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=b.project_id AND g.status='paused'))) AND NOT EXISTS (SELECT 1 FROM direct_root_children dc WHERE dc.job_id=lane.id AND (EXISTS(SELECT 1 FROM task_holds dh WHERE dh.task_id=dc.parent_task_id AND dh.status='active') OR ` + earlierChildPendingApproval + ` OR ` + earlierDirectChildLocalGate + `)) AND NOT EXISTS (SELECT 1 FROM po_coordination_children cc JOIN po_coordination_requests cr ON cr.response_id=cc.response_id WHERE cc.job_id=lane.id AND (EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=cr.task_id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=cr.task_id AND ap.status='pending') OR EXISTS(SELECT 1 FROM project_goals g WHERE g.project_id=cr.project_id AND g.status='paused'))))))) AND
			        (j.kind!='work' OR EXISTS(SELECT 1 FROM project_workspace_roots r WHERE r.project_id=j.project_id) OR EXISTS(SELECT 1 FROM persistent_workspace_jobs pw WHERE pw.job_id=j.id) OR EXISTS(SELECT 1 FROM clean_workspace_jobs cw WHERE cw.job_id=j.id) OR EXISTS(SELECT 1 FROM retained_checkout_intents lease WHERE lease.work_job_id=j.id) OR NOT EXISTS
				         (SELECT 1 FROM jobs w WHERE w.id!=j.id AND w.project_id=j.project_id AND w.kind='work' AND w.status IN ('submitted','running','uncertain')
				          AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=w.id)))`

func (s *Service) claimLocked(active map[string]bool) (*job, error) {
	return s.claimLockedMode(active, false)
}

func (s *Service) claimLockedMode(active map[string]bool, controlOnly bool) (*job, error) {
	if s.updateDrain != nil {
		return nil, nil
	}
	if !s.runtimeReady() {
		return nil, nil
	}
	var selected *job
	err := s.write(func(tx *sql.Tx) error {
		var enabled bool
		var reserve int
		if err := tx.QueryRow("SELECT enabled,reserve FROM usage_settings WHERE id=1").Scan(&enabled, &reserve); err != nil {
			return err
		}
		paused := enabled && s.usageBlocked(reserve)
		if err := settleStaleReplanParentWakes(tx); err != nil {
			return err
		}
		query := `
			SELECT ` + jobColumns + ` FROM jobs j
			WHERE j.next_at<=? AND NOT EXISTS(SELECT 1 FROM po_review_batch_members bm WHERE bm.member_id=j.id) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id) AND NOT EXISTS(SELECT 1 FROM isolated_direct_assignments iw WHERE iw.job_id=j.id AND (iw.blocked=1 OR EXISTS(SELECT 1 FROM jobs live WHERE live.agent_id=j.agent_id AND live.id<>j.id AND live.status IN ('submitted','running')))) AND NOT EXISTS(SELECT 1 FROM independent_review_workspaces iw WHERE iw.job_id=j.id AND (iw.blocked=1 OR EXISTS(SELECT 1 FROM jobs live WHERE live.agent_id=j.agent_id AND live.id<>j.id AND live.status IN ('submitted','running')))) AND NOT EXISTS(SELECT 1 FROM independent_po_continuation_workspaces iw WHERE iw.job_id=j.id AND (iw.blocked=1 OR EXISTS(SELECT 1 FROM jobs live WHERE live.agent_id=j.agent_id AND live.id<>j.id AND live.status IN ('submitted','running')))) AND
			  (j.status IN ('submitted','running') OR
			    (` + pendingClaimPredicate + `))`
		args := []any{now(), paused}
		if controlOnly {
			query += " AND EXISTS(SELECT 1 FROM agents a WHERE a.id=j.agent_id AND a.role IN ('root','po'))"
		}
		if len(active) != 0 {
			query += " AND j.agent_id NOT IN (" + strings.Repeat("?,", len(active)-1) + "?)"
			for id := range active {
				args = append(args, id)
			}
		}
		candidate, err := scanJob(tx.QueryRow(query+" ORDER BY j.next_at,j.rowid LIMIT 1", args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if candidate.Kind == "scope_review" || candidate.Kind == "scope_decision" {
			if candidate.Status == "pending" {
				_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Legacy scope handoff is retired; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
			} else {
				_, err = tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='Legacy scope handoff retired after an unsettled start; inspect before any new action.' WHERE id=? AND status IN ('submitted','running')`, candidate.ID)
			}
			return err
		}
		if err := json.Unmarshal(candidate.request, &candidate.Request); err != nil {
			return fmt.Errorf("decode durable job %s: %w", candidate.ID, err)
		}
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			assessment, err := productPlanningWakeAssessment(tx, candidate.job)
			if err != nil {
				return err
			}
			if assessment != "" {
				rows, _, err := assessedProductWorkRows(tx, candidate.job, assessment)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='The saved work or its authority changed after the answer assessment. No action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
					return err
				}
			}
			grouped, fresh, err := planRetirementGroupingCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if grouped && !fresh {
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Planning correction authority changed before start; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				// A parent left with no other owner gets the one stale
				// disposition on this correction job's keys instead.
				if disposed, err := s.disposeStaleGrouping(tx, candidate.job, nil, runtimeapi.Result{}, true); err != nil || disposed {
					return err
				}
				return workflowNotice(tx, candidate.Project, "retirement-grouping:"+candidate.ID, "The planning correction was skipped because the task or its authority changed. No action was taken.")
			}
			production, current, err := emptyProductionCorrectionCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if production && !current {
				if _, err := tx.Exec("UPDATE jobs SET status='completed',diagnostic='Production correction authority changed before start; no action was taken.' WHERE id=? AND status='pending'", candidate.ID); err != nil {
					return err
				}
				return workflowNotice(tx, candidate.Project, "empty-production-stale:"+candidate.ID, "The production correction was skipped because task authority changed or another turn owns the next step.")
			}
			bound, current, err := planRetirementCorrectionCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if (bound && (!current || !candidate.Request.PlanRetirementOnly)) || (!bound && candidate.Request.PlanRetirementOnly) {
				_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Plan retirement correction authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
				return err
			}
		}
		if candidate.Status == "pending" && runtimeapi.IsPlanRowDecisionJob(candidate.Kind) {
			current, err := scopedPlanDecisionCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if !current {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Plan row assessment authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if candidate.Kind == runtimeapi.PlanRowDecisionKind {
					if err = finishPlanRowReview(tx, candidate.ID); err != nil {
						return err
					}
				}
				if err = operatorRootNotice(tx, candidate.Project, candidate.Request.TaskID, "The plan row assessment could not start because its pinned authority changed. It did not dispatch work or change the row."); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, candidate.Project)
			}
		}
		if candidate.Status == "pending" && candidate.Kind == runtimeapi.LocalHoldDecisionReviewKind {
			_, current, err := s.localHoldDecisionReviewCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if !current {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Local hold decision review authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if err = operatorRootNotice(tx, candidate.Project, candidate.Task,
					"Root's decision review could not start because its pinned decision was unavailable. The review did not change the hold."); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, candidate.Project)
			}
		}
		if candidate.Status == "pending" && candidate.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
			fenced, err := localHoldAnswerAssessmentFenced(tx, candidate.Agent)
			if err != nil {
				return err
			}
			if fenced {
				if err = settleFencedLocalHoldAnswer(tx, candidate.job); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, candidate.Project)
			}
			current, err := s.localHoldAnswerAssessmentCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if !current {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Local hold answer authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				text, err := rootHoldAssessmentNotice(tx, candidate.ID,
					"The project owner could not start the answer assessment because its pinned decision was unavailable. The assessment did not change the hold.",
					"The hold assessment could not start because its pinned evidence or authority changed. The assessment did not change the hold.")
				if err != nil {
					return err
				}
				if err = operatorRootNotice(tx, candidate.Project, candidate.Task, text); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, candidate.Project)
			}
		}
		if candidate.Status == "pending" && candidate.Request.AllowTechnicalHoldResolution {
			current, err := s.technicalHoldReviewCurrent(tx, candidate.Source, candidate.Task, candidate.Project, candidate.Agent, candidate.ID)
			if err != nil {
				return err
			}
			if !current {
				_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Technical hold review authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_hold_investigation" {
			bound, valid, err := s.fallbackAssessmentCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !valid {
				_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Technical hold assessment authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			custodyBound, custodyCurrent, custodyErr := s.currentCustodyContinuation(tx, candidate.job)
			if custodyErr != nil {
				return custodyErr
			}
			if custodyBound && !custodyCurrent {
				_, custodyErr = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Recovered continuation authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID)
				return custodyErr
			}
			bound, current, err := s.validIndependentParentOutcome(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !current {
				return settleStaleIndependentParentOutcome(tx, candidate.job)
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "work" {
			if bound, current, err := stalledBacklogSliceCurrent(tx, candidate.job); err != nil {
				return err
			} else if bound && !current {
				_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Saved backlog slice authority changed before start.' WHERE id=? AND status='pending'`, candidate.ID)
				return err
			}
			if bound, ok, err := isolatedChildAllowed(tx, candidate.job); err != nil {
				return err
			} else if bound && !ok {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Isolated work scope changed; no execution started.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND status='queued'`, candidate.Task); err != nil {
					return err
				}
				return workflowNotice(tx, candidate.Project, "isolated-stale:"+candidate.ID, "An isolated worker assignment was not started because its scope changed.")
			}
			bound, current, err := independentOutcomeChildCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !current {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Independent child work authority changed; no execution started.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND status='queued'`, candidate.Task); err != nil {
					return err
				}
				return workflowNotice(tx, candidate.Project, "independent-stale:"+candidate.ID, "An independent worker assignment was not started because its authority changed; request a current assignment before continuing.")
			}
		}
		if candidate.Status == "pending" && candidate.Agent == root && candidate.Project == "" &&
			(candidate.Kind == "approval_approved" || candidate.Kind == "approval_denied") {
			if _, err := tx.Exec("UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status='pending'",
				"Private Root approval answer recorded without a project action.", candidate.ID); err != nil {
				return err
			}
			return nil
		}
		if candidate.Status == "pending" && candidate.Kind == runtimeapi.ProjectReportDecisionAssessmentKind {
			if err := reportDecisionAssessmentCurrent(tx, candidate.job); err != nil {
				if !errors.Is(err, errWorkflow) {
					return err
				}
				if _, err := tx.Exec("UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status='pending'", err.Error(), candidate.ID); err != nil {
					return err
				}
				return operatorRootNotice(tx, candidate.Project, candidate.Task, "Your decision was recorded. The original report owner is no longer available for its assessment.")
			}
		}
		if candidate.Status == "pending" && runtimeapi.IsAcceptedReportFeedback(candidate.Kind) {
			current, err := s.acceptedFeedbackCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			if !current {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Accepted report feedback evidence changed before launch.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				return operatorRootNotice(tx, candidate.Project, "", "The accepted report feedback review was withheld because its goal, evidence, or appointed owner changed.")
			}
		}
		if candidate.Status == "pending" && candidate.Request.BacklogMilestonePublication {
			if err := s.backlogMilestoneRequestCurrent(tx, candidate.job); err != nil {
				if !errors.Is(err, errWorkflow) {
					return err
				}
				_, err = tx.Exec("UPDATE jobs SET status='completed',diagnostic=? WHERE id=? AND status='pending'", err.Error(), candidate.ID)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "operator_message" && candidate.Task == "" && candidate.Request.Role == "po" {
			var reply runtimeapi.Message
			err := tx.QueryRow(`SELECT m.id,m.sender,m.role,m.text FROM fenced_po_direct_receipts d
	 JOIN messages m ON m.id=d.reply_id AND m.sender=? AND m.recipient='operator' AND m.project_id=?
	 WHERE d.original_job_id=? AND d.source_id=?
 AND NOT EXISTS(SELECT 1 FROM job_attempt_timing timing WHERE timing.job_id=d.original_job_id)`,
				candidate.Agent, candidate.Project, candidate.ID, candidate.Source).Scan(&reply.ID, &reply.Sender, &reply.Role, &reply.Text)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil {
				if !slices.ContainsFunc(candidate.Request.Context, func(m runtimeapi.Message) bool { return m.ID == reply.ID }) {
					candidate.Request.Context = append(candidate.Request.Context, reply)
				}
				candidate.Request.Instructions += "\nThe operator already received the earlier private acknowledgement included in context. Only report materially new information or use the ordinary authorized work route if there is actionable work."
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && candidate.Kind == runtimeapi.FencedPODirectReceiptKind {
			current, err := s.fencedPODirectReceiptCurrent(tx, candidate.job)
			if err != nil {
				return err
			}
			fenced, err := fencedPODirectReceiptFenceCurrent(tx, candidate.ID)
			if err != nil {
				return err
			}
			if !current || !fenced {
				return s.finishInvalidFencedPODirectReceipt(tx, candidate.ID)
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_evidence" {

			if bound, valid, err := s.fencedPOEvidenceCurrent(tx, candidate.job); err != nil {
				return err
			} else if bound && !valid {
				return blockFencedPOEvidence(tx, candidate.ID)
			}
		}
		if candidate.Status == "pending" {
			if bound, valid, err := s.currentReceiptRetry(tx, candidate.job); err != nil {
				return err
			} else if bound && !valid {
				_, err = tx.Exec(`UPDATE jobs SET diagnostic='Independent review requires inspection before launch.' WHERE id=? AND status='pending'`, candidate.ID)
				return err
			}
		}
		var continuation int
		if err := tx.QueryRow(`SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=?`, candidate.ID).Scan(&continuation); err != nil {
			return err
		}
		if continuation == 0 && candidate.Request.IndependentPOContinuationIsolation && candidate.Status == "pending" {
			_, err := tx.Exec(`UPDATE jobs SET diagnostic='Independent review requires inspection before launch.' WHERE id=? AND status='pending'`, candidate.ID)
			return err
		}
		if continuation != 0 && candidate.Status == "pending" {
			valid, err := s.validIndependentPOContinuation(tx, candidate.job)
			if err != nil {
				return err
			}
			if !valid {
				_, err = tx.Exec(`UPDATE independent_po_continuation_workspaces SET blocked=1 WHERE job_id=?`, candidate.ID)
				return err
			}
		}
		var independent int
		if err := tx.QueryRow(`SELECT count(*) FROM independent_review_workspaces WHERE job_id=?`, candidate.ID).Scan(&independent); err != nil {
			return err
		}
		if independent == 0 && candidate.Request.IndependentReviewIsolation && candidate.Status == "pending" {
			_, err := tx.Exec(`UPDATE jobs SET diagnostic='Independent review requires inspection before launch.' WHERE id=? AND status='pending'`, candidate.ID)
			return err
		}
		if independent != 0 && candidate.Status == "pending" {
			valid, err := s.validIndependentReview(tx, candidate.job)
			if err != nil {
				return err
			}
			if !valid {
				_, err = tx.Exec(`UPDATE independent_review_workspaces SET blocked=1 WHERE job_id=?`, candidate.ID)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "assignment" {
			if bound, ok, err := validIsolatedDirectAssignment(tx, candidate.job); err != nil {
				return err
			} else if bound && !ok {
				if _, err = tx.Exec(`UPDATE isolated_direct_assignments SET blocked=1 WHERE job_id=?`, candidate.ID); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE jobs SET diagnostic='Isolated assignment requires inspection before launch.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				return workflowNotice(tx, candidate.Project, "isolated-assignment-stale:"+candidate.ID, "An isolated PO assignment was not started because its authority or custody changed.")
			}
			bound, ok, err := directRootAssignmentValid(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !ok {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Assignment authority changed before launch; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				_, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND status='assigned'`, candidate.Task)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "work" {
			bound, ok, err := backlogChildCurrent(tx, candidate.Task)
			if err != nil {
				return err
			}
			if bound && !ok {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Backlog plan authority changed before launch; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				_, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND status='queued'`, candidate.Task)
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == runtimeapi.SnapshotStaffingKind {
			current, err := snapshotStaffingRunnable(tx, candidate.ID)
			if err != nil {
				return err
			}
			if !current {
				return settleStaleSnapshotStaffing(tx, candidate.ID, candidate.Project)
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_backlog_plan" {
			p := candidate.Request.BacklogPlan
			if p == nil {
				return fmt.Errorf("invalid backlog plan request")
			}
			if p.PreparationOnly {
				_, valid, err := s.stalledBacklogPreparationCurrent(tx, candidate.job)
				if err != nil {
					return err
				}
				if !valid {
					if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Saved backlog conditions changed before the independent planning turn started.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
						return err
					}
					_, err = s.scheduleStalledBacklogPreparation(tx, p.SnapshotID, "", "")
					return err
				}
			} else {
				ok, err := backlogSnapshotCurrent(tx, p.SnapshotID)
				if err != nil {
					return err
				}
				var n int
				if err = tx.QueryRow(`SELECT count(*) FROM backlog_plan_turns t JOIN backlog_snapshots b ON b.id=t.snapshot_id WHERE t.source_id=? AND b.id=? AND b.parent_id=? AND b.project_id=? AND b.po_id=? AND t.first_ordinal=?`, candidate.Source, p.SnapshotID, p.ParentTaskID, candidate.Project, candidate.Agent, p.Cursor).Scan(&n); err != nil {
					return err
				}
				if !ok || n != 1 {
					_, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Backlog snapshot authority changed; no planning effect was applied.' WHERE id=? AND status='pending'`, candidate.ID)
					return err
				}
			}
			text, err := standingBacklogDirectionContext(tx, p.SnapshotID)
			if err != nil {
				return err
			}
			if text != p.StandingGuidance {
				var attempted bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, candidate.ID).Scan(&attempted); err != nil {
					return err
				}
				if attempted {
					return s.replaceStandingDirectionPlan(tx, candidate.job, text, nil)
				}
				p.StandingGuidance = text
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && (candidate.Kind == "po_followup" || candidate.Kind == "root_independent_backlog") {
			bound, ok, err := independentWakeValid(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !ok {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Independent wake authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, candidate.Project)
			}
			if bound && candidate.Kind == "root_independent_backlog" {
				ready, err := independentTargetAvailable(tx, candidate.Source)
				if err != nil {
					return err
				}
				if ready {
					var sourceJob string
					if err = tx.QueryRow(`SELECT source_job_id FROM independent_parent_wakes WHERE wake_source_id=? AND outcome='root' AND next_task_id IS NULL`, candidate.Source).Scan(&sourceJob); err != nil {
						return err
					}
					if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Existing authorized assignment became ready; Root assessment did not start.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
						return err
					}
					if _, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='pending',wake_source_id=NULL,grant_origin=NULL,root_disposition='existing assignment became ready; assessment not started' WHERE source_job_id=? AND outcome='root' AND next_task_id IS NULL`, sourceJob); err != nil {
						return err
					}
					return s.tryDispatchIndependentParent(tx, sourceJob)
				}
				activePlan, err := backlogPlanActive(tx, candidate.Project)
				if err != nil {
					return err
				}
				if activePlan {
					if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Current backlog plan owns ready admission; Root assessment did not start.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
						return err
					}
					_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_disposition='current backlog plan owns ready admission' WHERE wake_source_id=? AND outcome='root'`, candidate.Source)
					return err
				}
				inherited, err := independentQueuedInheritedGrant(tx, candidate.Source)
				if err != nil {
					return err
				}
				if inherited {
					if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Existing backlog grant already produced this successor; Root assessment did not start.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
						return err
					}
					_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_disposition='existing backlog grant already produced this successor; fresh authority required' WHERE wake_source_id=? AND outcome='root'`, candidate.Source)
					return err
				}
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			bound, ok, err := s.parentAttachmentCorrectionValid(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !ok {
				if err = addMessage(tx, newID(), "service", candidate.Agent, "system", "The selected-feedback correction became stale before launch; no action was taken.", candidate.Project, candidate.Task); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Correction authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, candidate.Project)
			}
			if bound {
				candidate.Request.ParentPlanning = true
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && (candidate.Kind == "root_coordination" || candidate.Kind == "po_coordination") {
			ok, err := coordinationValid(tx, candidate.Source, candidate.Project, candidate.Task)
			if err != nil {
				return err
			}
			if !ok {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Coordination authority changed; no action was taken.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, candidate.Project)
			}
		}
		if candidate.Status == "pending" && candidate.Request.FastHandoff {
			_, _, ok, e := validFastHandoff(tx, candidate.Source, candidate.Task, candidate.Project, candidate.Agent, candidate.ID)
			if e != nil {
				return e
			}
			if !ok {
				_, e = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Fast continuation is no longer eligible; use the ordinary scope path.' WHERE id=? AND status='pending'`, candidate.ID)
				return e
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "work" {
			bound, valid, err := directRootChildValid(tx, candidate.job)
			if err != nil {
				return err
			}
			if bound && !valid {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Direct assignment authority changed before launch; no execution started.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND owner_id=? AND status='queued'`, candidate.Task, candidate.Agent); err != nil {
					return err
				}
				return workflowNotice(tx, candidate.Project, "direct-stale:"+candidate.ID, "A worker assignment was not started because its direct authority changed; request a current assignment before continuing.")
			}
			bound, valid, err = coordinationChildValid(tx, candidate.ID, false)
			if err != nil {
				return err
			}
			if bound && !valid {
				if _, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Coordination authority changed before launch; no execution started. Replan under current authority.' WHERE id=? AND status='pending'`, candidate.ID); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND owner_id=? AND status='queued'`, candidate.Task, candidate.Agent); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) SELECT ?,parent_task_id,child_task_id FROM po_work_items WHERE child_task_id=? ON CONFLICT(job_id) DO NOTHING`, candidate.ID, candidate.Task); err != nil {
					return err
				}
				if err = s.reconcileCoordinationChild(tx, candidate.job); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, candidate.Project)
			}
			fast, ok, e := validFastChild(tx, candidate.ID)
			if e != nil {
				return e
			}
			if fast && !ok {
				changed, e := fastChildGoalRevisionChanged(tx, candidate.ID)
				if e != nil {
					return e
				}
				if changed {
					if _, e = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='Fast assignment goal revision changed before launch; no execution started. Replan under the current goal.' WHERE id=? AND status='pending'`, candidate.ID); e != nil {
						return e
					}
					if _, e = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND project_id=? AND status='queued'`, candidate.Task, candidate.Project); e != nil {
						return e
					}
					return workflowNotice(tx, candidate.Project, "fast-stale:"+candidate.ID, "A fast assignment was not started because its authorized goal changed; replan under the current goal.")
				}
				_, e = tx.Exec(`UPDATE jobs SET diagnostic='Fast assignment authority changed before launch; inspect before continuing.',next_at=? WHERE id=? AND status='pending'`, now()+s.opts.Poll.Milliseconds(), candidate.ID)
				return e
			}
		}
		if candidate.Status == "pending" {
			var path, identity, source string
			e := tx.QueryRow(`SELECT path,identity,source_job_id FROM workspace_reuse_leases WHERE job_id=?`, candidate.ID).Scan(&path, &identity, &source)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if e == nil {
				proven, proofErr := workspaceSourceProven(tx, source)
				if proofErr != nil {
					return proofErr
				}
				if !proven {
					_, err = tx.Exec(`UPDATE jobs SET diagnostic=?,next_at=? WHERE id=? AND status='pending'`, "Retained workspace source provenance changed; no execution started.", now()+s.opts.Poll.Milliseconds(), candidate.ID)
					return err
				}
				actual, statErr := workspaceIdentity(path)
				if path != candidate.Request.Workspace || statErr != nil || actual != identity {
					_, err = tx.Exec(`UPDATE jobs SET diagnostic=?,next_at=? WHERE id=? AND status='pending'`, "Retained workspace identity changed; no execution started.", now()+s.opts.Poll.Milliseconds(), candidate.ID)
					return err
				}
			}
		}
		if candidate.Status == "pending" {
			var first int
			if err := tx.QueryRow(`SELECT count(*) FROM attachment_alias_first_claim WHERE job_id=?`, candidate.ID).Scan(&first); err != nil {
				return err
			}
			if first == 1 {
				if err := s.attachmentAliases(tx, &candidate.job); err != nil {
					return err
				}
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
				if _, err = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, candidate.ID); err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "work" && candidate.Request.Role == "worker" {
			var enabled int
			if err := tx.QueryRow(`SELECT count(*) FROM operator_preview_workers WHERE agent_id=? AND project_id=?`, candidate.Agent, candidate.Project).Scan(&enabled); err != nil {
				return err
			}
			candidate.Request.OperatorPreviews = enabled == 1
			candidate.request, err = json.Marshal(candidate.Request)
			if err != nil {
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			var parentHoldProgress int
			if err := tx.QueryRow(`SELECT count(*) FROM po_parent_hold_progress_recoveries WHERE source_id=? AND task_id=?`, candidate.Source, candidate.Task).Scan(&parentHoldProgress); err != nil {
				return err
			}
			if parentHoldProgress != 0 {
				candidate.Request.ParentHoldProgressReview = true
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
			var childReceiptOnly int
			if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_child_receipt_recoveries WHERE source_id=? AND task_id=?)+(SELECT count(*) FROM po_child_receipt_corrections WHERE source_id=? AND task_id=?)`, candidate.Source, candidate.Task, candidate.Source, candidate.Task).Scan(&childReceiptOnly); err != nil {
				return err
			}
			var childHoldReview int
			if err := tx.QueryRow(`SELECT count(*) FROM po_child_hold_progress_recoveries WHERE source_id=? AND task_id=?`, candidate.Source, candidate.Task).Scan(&childHoldReview); err != nil {
				return err
			}
			if childHoldReview != 0 && childReceiptOnly == 0 {
				candidate.Request.ChildHoldReview = true
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
			if childReceiptOnly != 0 {
				candidate.Request.ChildReceiptOnly = true
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
			var reportOnly int
			if err := tx.QueryRow(`SELECT count(*) FROM po_report_recoveries WHERE source_id=? AND task_id=?`, candidate.Source, candidate.Task).Scan(&reportOnly); err != nil {
				return err
			}
			if reportOnly != 0 {
				var attempted bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, candidate.ID).Scan(&attempted); err != nil {
					return err
				}
				// Legacy never-claimed rows have no native request identity yet.
				// Once an attempt exists, preserve its request byte-for-byte.
				if !attempted {
					candidate.Request.Instructions = stripArtifactFeedback(candidate.Request.Instructions)
					candidate.Request.ReportOnly = true
					candidate.Request.ReferenceSelection = false
					candidate.Request.CleanWorkspaceSelection = false
					candidate.Request.TechnicalHoldSelection = false
					candidate.Request.AllowTechnicalHoldResolution = false
					candidate.Request.POCoordination = false
					candidate.Request.ParentPlanning = false
					candidate.Request.InitialProjectPlan = false
					candidate.Request.ArtifactRecovery = false
					candidate.Request.ReplanPlanRows = nil
					candidate.Request.DeltaPlanning = false
					candidate.Request.CurrentPlanRows = nil
					candidate.Request.CurrentPlanTruncated = false
					candidate.request, err = json.Marshal(candidate.Request)
					if err != nil {
						return err
					}
				}
			}
			if candidate.Request.Role == "po" && childReceiptOnly == 0 && reportOnly == 0 {
				var parentPlanning int
				if err := tx.QueryRow(`SELECT count(*) FROM po_followups f JOIN tasks t ON t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='assigned' JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0 WHERE f.source_id=? AND f.phase='assigned' AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)`, candidate.Task, candidate.Project, candidate.Agent, candidate.Source).Scan(&parentPlanning); err != nil {
					return err
				}
				if parentPlanning == 1 {
					candidate.Request.ParentPlanning = true
					candidate.request, err = json.Marshal(candidate.Request)
					if err != nil {
						return err
					}
				}
			}
		}
		var preserveAttemptedReport bool
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_report_recoveries WHERE source_id=? AND task_id=?) AND EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, candidate.Source, candidate.Task, candidate.ID).Scan(&preserveAttemptedReport); err != nil {
				return err
			}
		}
		if candidate.Status == "pending" && (candidate.Request.ParentHoldProgressReview || candidate.Request.ChildHoldReview || candidate.Request.ChildReceiptOnly) && strings.Contains(candidate.Request.Instructions, artifactFeedbackStart) {
			var attempted bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, candidate.ID).Scan(&attempted); err != nil {
				return err
			}
			if !attempted {
				candidate.Request.Instructions = stripArtifactFeedback(candidate.Request.Instructions)
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && !preserveAttemptedReport && candidate.Request.ReferenceSelection && (candidate.Request.FastHandoff || candidate.Request.POIntake || candidate.Request.LocalHoldSupervisor || candidate.Request.ParentHoldProgressReview || candidate.Request.ChildHoldReview || candidate.Request.ChildReceiptOnly || candidate.Request.ReportOnly || len(candidate.Request.ReviewBatch) != 0) {
			candidate.Request.ReferenceSelection = false
			candidate.Request.CleanWorkspaceSelection = false
			candidate.Request.TechnicalHoldSelection = false
			candidate.Request.AllowTechnicalHoldResolution = false
			candidate.Request.ReplanPlanRows = nil
			candidate.Request.DeltaPlanning = false
			candidate.Request.CurrentPlanRows = nil
			candidate.Request.CurrentPlanTruncated = false
			candidate.request, err = json.Marshal(candidate.Request)
			if err != nil {
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "operator_message" && !candidate.Request.LocalCandidateIntake && candidate.Request.RootExistingTask == nil && ordinaryRootContextRefresh(candidate.Request) {
			a, err := getAgent(tx, root)
			if err != nil {
				return err
			}
			var parent string
			err = tx.QueryRow(`SELECT parent_id FROM message_replies WHERE message_id=?`, candidate.Source).Scan(&parent)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			candidate.Request.Context, err = s.runtimeContext(tx, a, "", "", parent, "operator_message", candidate.Source)
			if err != nil {
				return err
			}
			snapshot, err := s.statusSnapshot(tx)
			if err != nil {
				return err
			}
			var input string
			if err = tx.QueryRow(`SELECT text FROM messages WHERE id=? AND sender='operator' AND recipient='root' AND role='operator' AND room_id='dm:operator:root'`, candidate.Source).Scan(&input); err != nil {
				return err
			}
			var canOffer bool
			if err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM message_attachments WHERE message_id=?)
 AND NOT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`,
				candidate.Source, candidate.ID).Scan(&canOffer); err != nil {
				return err
			}
			if canOffer {
				options, existing, err := fastAssignmentOptions(tx, candidate.ID, input)
				if err != nil {
					return err
				}
				if existing != nil {
					candidate.Request.FastRouting = true
					candidate.Request.RootExistingTask = existing
					if existing.Confirmed {
						s.fastRoutineEffort(&candidate.Request)
					}
					snapshot += "\nPreviously authorized assignment eligible for scoped continuation. A reference is context; only an actual request to continue this work authorizes routing.\n" + options
				}
			}
			clarifications, err := pendingRootReplyGuidance(tx, candidate.ID, candidate.Source)
			if err != nil {
				return err
			}
			candidate.Request.Instructions = snapshot + clarifications + "\n" + candidate.Request.Instructions
			candidate.request, err = json.Marshal(candidate.Request)
			if err != nil {
				return err
			}
		}
		if candidate.Status == "pending" && candidate.Request.FastHandoff {
			var attempts int
			if err := tx.QueryRow(`SELECT count(*) FROM job_attempt_timing WHERE job_id=?`, candidate.ID).Scan(&attempts); err != nil {
				return err
			}
			// A prior claim may already have a native journal, even when a safe
			// no-start retry returned the job to pending. Never alter that request.
			if attempts == 0 {
				snapshot, err := s.fastHandoffStatus(tx, &candidate.job, active)
				if err != nil {
					return err
				}
				candidate.Request.Instructions += "\n\n" + snapshot
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "po_followup" {
			instructions, transfer, skipped, e := s.prepareBacklogTransferClaim(tx, candidate.job)
			refreshed := transfer && instructions != ""
			if e == nil && !transfer {
				instructions, refreshed, e = refreshSnapshotWorkerOffer(tx, candidate.job)
			}
			if e == nil && skipped {
				return nil
			}
			if e != nil {
				return e
			}
			if refreshed {
				candidate.Request.Instructions = instructions
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" {
			instructions, err := refreshOrdinaryPOPlanning(tx, candidate.job)
			if err != nil {
				return err
			}
			if instructions != "" {
				candidate.Request.Instructions = instructions
				candidate.request, err = json.Marshal(candidate.Request)
				if err != nil {
					return err
				}
			}
		}
		if candidate.Status == "pending" && candidate.Kind == "review" {
			candidate, err = s.prepareReviewBatch(tx, candidate)
			if err != nil {
				return err
			}
		}
		next := candidate.Status
		if next == "pending" {
			next = "submitted"
		}
		if candidate.Status == "pending" && runtimeapi.ScopedProjectDecisionAllowed(candidate.Request) {
			var attempted bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)", candidate.ID).Scan(&attempted); err != nil {
				return err
			}
			if !attempted {
				offer, err := projectApprovalOffer(tx, &candidate.Request)
				if err != nil {
					return err
				}
				if offer != "" {
					candidate.Request.Instructions += offer
					candidate.request, err = json.Marshal(candidate.Request)
					if err != nil {
						return err
					}
				}
			}
		}

		if candidate.Status == "pending" && candidate.Kind == "review" {
			var attempted bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)", candidate.ID).Scan(&attempted); err != nil {
				return err
			}
			if !attempted {
				scope, err := readBacklogMilestone(tx, candidate.job)
				if err != nil {
					return err
				}
				if err := offerReceiptEvidence(tx, &candidate.job, scope); err != nil {
					return err
				}
				var projected bool
				if candidate.Request.IndependentReviewIsolation && scope.receipt != "" {
					_, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: candidate.Task})
					if err != nil {
						return err
					}
					if current {
						projected, err = projectStalledReceiptContent(tx, &candidate.Request, scope, true)
						if err != nil {
							return err
						}
					}
				}
				revision, offerRevision, err := s.currentStalledRevisionScope(tx, candidate.job)
				if err != nil {
					return err
				}
				if offerRevision {
					offer := revision.offer()
					candidate.Request.ReceiptRevision = &offer
					candidate.Request.StalledReceiptDecision = true
					history, err := stalledRevisionReviewHistory(tx, candidate.job, revision)
					if err != nil {
						return err
					}
					var retry bool
					err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM stalled_receipt_disposition_retries WHERE review_job_id=? AND receipt_id=?)`,
						candidate.ID, revision.receipt).Scan(&retry)
					if err != nil {
						return err
					}
					if retry {
						history = "The previous review returned no actionable change. If the receipt meets the assigned criteria, use the offered acceptance disposition. If it does not, identify one concrete correction and its expected result. If the evidence is insufficient, defer with the specific missing evidence. Do not copy the earlier invalid action.\n" + history
					}
					candidate.Request.StalledReceiptHistory = history

				}
				guide := ""
				if !privateStalledReceiptReassessment(candidate.Request.Instructions) {
					guide = scope.optIn()
				}
				if guide != "" || projected || offerRevision {
					candidate.Request.Instructions += guide
					candidate.request, err = json.Marshal(candidate.Request)
					if err != nil {
						return err
					}
				}
			}
		}

		if candidate.Status == "pending" && ordinaryPOStandingGuidance(candidate.job) {
			var attempted bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)", candidate.ID).Scan(&attempted); err != nil {
				return err
			}
			if !attempted {
				text, err := currentPOProjectStandingGuidance(tx, candidate.job)
				if err != nil {
					return err
				}
				if text != "" {
					candidate.Request.Instructions += text
					candidate.request, err = json.Marshal(candidate.Request)
					if err != nil {
						return err
					}
				}
			}
		}

		if _, err := tx.Exec("UPDATE jobs SET status=?,next_at=?,request=? WHERE id=?",
			next, now()+s.opts.Poll.Milliseconds(), candidate.request, candidate.ID); err != nil {
			return err
		}
		if candidate.Status == "pending" {
			if err := timingClaim(tx, candidate.ID); err != nil {
				return err
			}
		}
		selected = &candidate.job
		return nil
	})
	return selected, err
}

func (s *Service) runJob(ctx context.Context, runner runtimeapi.Runner, j job) error {
	if j.Status == "pending" {
		if err := ctx.Err(); err != nil {
			return s.disposition(j.ID, "pending", "", 0)
		}
		stopped, err := s.projectStopped(j.Project)
		if err != nil {
			return err
		}
		if stopped {
			return s.disposition(j.ID, "pending", "", 0)
		}
		s.startMu.Lock()
		cleanPath, clean, cleanErr := s.prepareCleanWorkspace(j)
		var blockErr error
		if clean && cleanErr != nil {
			if j.Kind == "po_followup" && j.Request.IndependentParentOutcome {
				var handled bool
				err := s.write(func(tx *sql.Tx) error {
					var e error
					handled, e = settleIndependentOutcomeStorageFailure(tx, j, false)
					return e
				})
				if handled || err != nil {
					s.startMu.Unlock()
					return err
				}
			}
			_, blockErr = s.db.Exec(`UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?`, j.ID)
		}
		var bound bool
		var prepareErr error
		if !clean {
			bound, prepareErr = s.preparePersistentWorkspace(j)
		}
		s.startMu.Unlock()
		if blockErr != nil {
			return blockErr
		}
		if clean && cleanErr != nil {
			return s.disposition(j.ID, "pending", "Clean workspace requires inspection before launch.", 0)
		}
		if cleanErr != nil {
			return cleanErr
		}
		cleanRebound := clean && j.Request.Workspace != cleanPath
		if cleanRebound {
			j.Request.Instructions = strings.Replace(j.Request.Instructions, "Your persistent project workspace is "+j.Request.Workspace, "Your clean per-job workspace is "+cleanPath, 1)
			j.Request.Workspace = cleanPath
		}
		if bound && prepareErr != nil {
			if e := s.markPersistentWorkspaceFault(j, prepareErr); e != nil {
				return e
			}
			return s.disposition(j.ID, "pending", "Persistent workspace requires inspection before launch.", 0)
		} else if prepareErr != nil {
			return prepareErr
		}
		if j.Kind == "work" {
			rebound := cleanRebound
			var planned string
			err := s.db.QueryRow(`SELECT path FROM project_workspace_jobs WHERE job_id=?`, j.ID).Scan(&planned)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && planned != j.Request.Workspace {
				result, state, recoverErr := runner.Recover(ctx, j.Request)
				if recoverErr != nil {
					var permanent interface{ PermanentRecovery() bool }
					if errors.As(recoverErr, &permanent) && permanent.PermanentRecovery() {
						return s.disposition(j.ID, "uncertain", recoverErr.Error(), 0)
					}
					return s.disposition(j.ID, "pending", "Workspace change awaits recovery evidence; retry when storage is available.", s.opts.Poll)
				}
				switch state {
				case runtimeapi.Completed:
					return s.finish(j, result)
				case runtimeapi.NotStarted:
					proof, ok := runner.(interface {
						CanRebindWorkspace(context.Context, runtimeapi.Request) (bool, error)
					})
					if !ok {
						return s.complete(j, runtimeapi.Result{}, nil, nil, errors.New("Workspace change requires a fresh work item; no execution started and the original receipt was preserved."))
					}
					allowed, proofErr := proof.CanRebindWorkspace(ctx, j.Request)
					if proofErr != nil {
						return s.disposition(j.ID, "pending", "Workspace change awaits recovery evidence; retry when storage is available.", s.opts.Poll)
					}
					if !allowed {
						return s.complete(j, runtimeapi.Result{}, nil, nil, errors.New("Workspace change requires a fresh work item; no execution started and the original receipt was preserved."))
					}
				default:
					return s.disposition(j.ID, "uncertain", "Workspace change withheld: prior execution outcome is uncertain.", 0)
				}
				old := j.Request.Workspace
				j.Request.Workspace = planned
				rebound = true
				j.Request.Instructions = strings.Replace(j.Request.Instructions, "Operator-authorized fresh job workspace: "+old+".", "Operator-authorized fresh job workspace: "+planned+".", 1)
			}
			if _, err := s.prepareWorkWorkspace(j.Project, j.ID, j.Request.Workspace); err != nil {
				return s.disposition(j.ID, "pending", workspacePrepareDiagnostic, s.opts.Poll)
			}
			j.Request.Scratch = ""
			if j.Request.StandingSource != nil {
				if err := s.prepareStandingWorkerReferences(&j); err != nil {
					return s.complete(j, runtimeapi.Result{}, nil, nil, err)
				}
			} else if !j.Request.RetainedCheckoutWork {
				if err := s.prepareScratch(j.ID); err != nil {
					log.Printf("optional scratch unavailable for work job: %v", err)
				} else {
					var created int
					err := s.db.QueryRow("SELECT created FROM job_scratch WHERE job_id=? AND cleaned=0", j.ID).Scan(&created)
					if err == nil && created == 1 {
						j.Request.Scratch = filepath.Join(s.dir, "scratch", j.ID)
					}
				}
			}
			if err := s.persistPreparedWorkRequest(&j, rebound); err != nil {
				return s.disposition(j.ID, "pending", "prepare request failed", s.opts.Poll)
			}
		}
		if err := s.materialize(j.Request); err != nil {
			var invalid invalidWorkerReferenceError
			if errors.As(err, &invalid) {
				return s.complete(j, runtimeapi.Result{}, nil, nil, err)
			}
			return s.disposition(j.ID, "pending", "prepare request: "+err.Error(), s.opts.Poll)
		}
		hold, err := s.shouldHoldUsageFor(j)
		if err != nil {
			if errors.Is(err, errQuotaRouteMismatch) {
				return s.disposition(j.ID, "pending", "inference provider binding mismatch; execution withheld", s.opts.Poll)
			}
			return s.disposition(j.ID, "pending", "usage policy unavailable", s.opts.Poll)
		}
		if hold {
			return s.disposition(j.ID, "pending", "weekly usage guard", s.opts.Poll)
		}
		var baseline workspaceSample
		var budget int64
		managed := false
		if j.Kind == "work" && j.Project != "" {
			var exists bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_workspace_jobs WHERE job_id=? AND path=? UNION SELECT 1 FROM workspace_reuse_leases WHERE job_id=? AND path=? UNION SELECT 1 FROM persistent_workspace_jobs WHERE job_id=? AND path=? UNION SELECT 1 FROM clean_workspace_jobs WHERE job_id=? AND path=?)`, j.ID, j.Request.Workspace, j.ID, j.Request.Workspace, j.ID, j.Request.Workspace, j.ID, j.Request.Workspace).Scan(&exists); err != nil {
				return err
			}
			// Shared default workspaces cannot be attributed to one job safely.
			managed = exists
			if managed {
				var err error
				budget, err = s.workspaceBudget(j.Project)
				if err != nil {
					return err
				}
				baseline, err = sampleWorkspace(ctx, j.Request.Workspace)
				if err != nil {
					if budget > 0 {
						return s.disposition(j.ID, "pending", "Workspace storage measurement unavailable; execution withheld.", s.opts.Poll)
					}
					managed = false
				} else {
					limited := budget > 0 && baseline.total > budget
					if err = s.saveWorkspaceReport(j.ID, j.Request.Workspace, workspaceReport(baseline, baseline, limited, limited)); err != nil {
						return err
					}
					if limited {
						return s.disposition(j.ID, "pending", "Workspace budget exceeded before launch; cleanup needed.", s.opts.Poll)
					}
				}
			}
		}
		monitorCtx, monitorCancel := context.WithCancel(ctx)
		var callbackEntered bool
		runCtx := runtimeapi.WithStartGate(monitorCtx, func(start func() error) error {
			return s.startGateForAttempt(monitorCtx, j, start, &callbackEntered)
		})
		if j.Kind == "work" && j.Project != "" {
			runCtx = runtimeapi.WithStartNotification(runCtx, func() {
				if err := s.workerStarted(j); err != nil {
					log.Printf("record worker start: %v", err)
				}
			})
		} else if j.Kind == "assignment" && j.Project != "" && j.Request.Role == "po" {
			runCtx = runtimeapi.WithStartNotification(runCtx, func() {
				if err := s.ownerAssignmentStarted(j); err != nil {
					log.Printf("record project owner start: %v", err)
				}
			})
		} else if (j.Kind == "po_continue" || j.Kind == "po_followup" || j.Kind == "review") && j.Project != "" && j.Request.Role == "po" {
			runCtx = runtimeapi.WithStartNotification(runCtx, func() {
				if err := s.ownerTurnStarted(j); err != nil {
					log.Printf("record project owner turn start: %v", err)
				}
			})
		}
		stopMonitor := make(chan struct{})
		monitorDone := make(chan string, 1)
		if managed {
			go func() {
				ticker := time.NewTicker(workspaceSampleInterval)
				defer ticker.Stop()
				for {
					select {
					case <-stopMonitor:
						monitorDone <- ""
						return
					case <-ticker.C:
						sample, e := sampleWorkspace(monitorCtx, j.Request.Workspace)
						if e != nil {
							if budget > 0 {
								monitorCancel()
								monitorDone <- "Workspace storage measurement failed during execution; outcome requires review."
								return
							}
							continue
						}
						limited := budget > 0 && sample.total > budget
						if e = s.saveWorkspaceReport(j.ID, j.Request.Workspace, workspaceReport(baseline, sample, limited, false)); e != nil && budget > 0 {
							monitorCancel()
							monitorDone <- "Workspace storage reporting failed during execution; outcome requires review."
							return
						}
						if limited {
							monitorCancel()
							monitorDone <- "Workspace budget exceeded during execution; cleanup needed and outcome requires review."
							return
						}
					}
				}
			}()
		} else {
			monitorDone <- ""
		}
		attempt := s.timingInvoke(j.ID)
		runCtx = s.observeJobCommands(runCtx, j.ID, attempt)
		result, err := runner.Execute(runCtx, j.Request)
		s.timingReturn(j.ID, attempt)
		close(stopMonitor)
		monitorReason := <-monitorDone
		monitorCancel()
		if managed {
			if sample, e := sampleWorkspace(context.Background(), j.Request.Workspace); e == nil {
				_ = s.saveWorkspaceReport(j.ID, j.Request.Workspace, workspaceReport(baseline, sample, budget > 0 && sample.total > budget, true))
			}
		}
		if monitorReason != "" && err != nil {
			return s.disposition(j.ID, "uncertain", monitorReason, 0)
		}
		if err == nil {
			return s.finish(j, result)
		}
		var directionChanged *standingDirectionChanged
		if errors.As(err, &directionChanged) {
			return s.complete(j, runtimeapi.Result{}, nil, nil, directionChanged)
		}
		if errors.Is(err, runtimeapi.ErrStartWithheld) {
			if j.Kind == runtimeapi.ReceiptEvidenceReplyKind {
				var stale *receiptEvidenceStartBlocked
				if errors.As(err, &stale) {
					return s.disposition(j.ID, "completed", stale.Error(), 0)
				}
				return s.disposition(j.ID, "pending", "Receipt clarification start was temporarily withheld.", s.opts.Poll)
			}
			var sourceBlocked *standingSourceStartBlocked
			if errors.As(err, &sourceBlocked) {
				if e := s.write(func(tx *sql.Tx) error {
					_, e := tx.Exec("UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?", j.ID)
					return e
				}); e != nil {
					return e
				}
				return s.disposition(j.ID, "pending", sourceBlocked.Error(), 0)
			}
			var checkoutBlocked *retainedCheckoutStartBlocked
			if errors.As(err, &checkoutBlocked) {
				return s.complete(j, runtimeapi.Result{}, nil, nil, checkoutBlocked)
			}
			if j.Kind == runtimeapi.SnapshotStaffingKind {
				var current bool
				if err := s.write(func(tx *sql.Tx) error {
					var err error
					current, err = snapshotStaffingRunnable(tx, j.ID)
					if err == nil && !current {
						return settleStaleSnapshotStaffing(tx, j.ID, j.Project)
					}
					return err
				}); err != nil || !current {
					return err
				}
			}
			if j.Request.IndependentPOContinuationIsolation {
				var marker int
				if e := s.db.QueryRow(`SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=?`, j.ID).Scan(&marker); e != nil {
					return e
				}
				if marker == 0 {
					return s.disposition(j.ID, "pending", "Independent review requires inspection before launch.", 0)
				}
			}
			if j.Request.IndependentReviewIsolation {
				var marker int
				if e := s.db.QueryRow(`SELECT count(*) FROM independent_review_workspaces WHERE job_id=?`, j.ID).Scan(&marker); e != nil {
					return e
				}
				if marker == 0 {
					return s.disposition(j.ID, "pending", "Independent review requires inspection before launch.", 0)
				}
			}
			return s.disposition(j.ID, "pending", "execution withheld before launch", 0)
		}
		var rejected interface{ PermanentNoLaunch() bool }
		if errors.As(err, &rejected) && rejected.PermanentNoLaunch() {
			return s.complete(j, runtimeapi.Result{}, nil, nil, err)
		}
		// A positive pre-submission rejection establishes that this attempt
		// started no effect, even when a project stop canceled its context.
		if delay, ok := capacityDelay(err); ok {
			if delay <= 0 {
				delay = time.Second
			}
			return s.disposition(j.ID, "pending", err.Error(), delay)
		}
		if ctx.Err() != nil {
			reason := unknownDiagnostic(runner, j.Request)
			if reason == defaultUnknownDiagnostic {
				reason = "interrupted; execution outcome requires review"
			}
			return s.disposition(j.ID, "uncertain", reason, 0)
		}
		return s.disposition(j.ID, "submitted", err.Error(), s.opts.Poll)
	}

	result, state, err := runner.Recover(ctx, j.Request)
	if err != nil {
		var permanent interface{ PermanentRecovery() bool }
		if errors.As(err, &permanent) && permanent.PermanentRecovery() {
			return s.disposition(j.ID, "uncertain", err.Error(), 0)
		}
		return s.disposition(j.ID, j.Status, err.Error(), s.opts.Poll)
	}
	switch state {
	case runtimeapi.NotStarted:
		if j.Status == "running" {
			return s.disposition(j.ID, "uncertain", "provider contradicted a previous running observation", 0)
		}
		return s.disposition(j.ID, "pending", "provider verified no execution", 0)
	case runtimeapi.Running:
		return s.disposition(j.ID, "running", "", s.opts.Poll)
	case runtimeapi.Completed:
		return s.finish(j, result)
	case runtimeapi.Unknown:
		return s.disposition(j.ID, "uncertain", unknownDiagnostic(runner, j.Request), 0)
	default:
		return s.disposition(j.ID, "uncertain", defaultUnknownDiagnostic, 0)
	}
}

const defaultUnknownDiagnostic = "provider could not determine the effect"

func unknownDiagnostic(runner runtimeapi.Runner, request runtimeapi.Request) string {
	source, ok := runner.(runtimeapi.DiagnosticReader)
	if !ok {
		return defaultUnknownDiagnostic
	}
	reason, err := source.Diagnostic(request)
	if err != nil || len(reason) > 256 || !utf8.ValidString(reason) || strings.IndexFunc(reason, unicode.IsControl) >= 0 {
		return defaultUnknownDiagnostic
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return defaultUnknownDiagnostic
	}
	return reason
}

func capacityDelay(err error) (time.Duration, bool) {
	var ptr *runtimeapi.CapacityError
	var value runtimeapi.CapacityError
	if errors.As(err, &ptr) && ptr != nil {
		return ptr.RetryAfter, true
	}
	if errors.As(err, &value) {
		return value.RetryAfter, true
	}
	return 0, false
}

func (s *Service) disposition(id, status, diagnostic string, delay time.Duration) error {
	return s.write(func(tx *sql.Tx) error {
		updated, err := tx.Exec("UPDATE jobs SET status=?,diagnostic=?,next_at=? WHERE id=? AND status IN ('submitted','running')",
			status, nullIfEmpty(diagnostic), now()+delay.Milliseconds(), id)
		if err != nil || status != "uncertain" {
			return err
		}
		var project sql.NullString
		var task sql.NullString
		var kind, source, recordedStatus, agentID string
		if err = tx.QueryRow("SELECT project_id,task_id,kind,source_id,status,agent_id FROM jobs WHERE id=?", id).Scan(&project, &task, &kind, &source, &recordedStatus, &agentID); err != nil {
			return err
		}
		if _, _, bound, err := supplementalReofferBinding(tx, job{ID: id}); err != nil {
			return err
		} else if bound {
			if n, err := updated.RowsAffected(); err != nil || n == 0 {
				return err
			}
			return operatorRootNotice(tx, project.String, task.String, "The evidence-based scheduling turn ended without a verified readiness decision. The deferred row and existing assignments are preserved.")
		}

		if kind == "po_followup" {
			bound, current, err := planRetirementGroupingCurrent(tx, job{ID: id, Task: task.String, Project: project.String, Agent: agentID, Source: source, Kind: kind})
			// Preserve the uncertainty fence. Stale grouping authority cannot
			// block the current task or wake its owners.
			if err != nil || (bound && !current) {
				return err
			}
		}
		if kind == runtimeapi.RootWorkerQuestionKind {
			if n, err := updated.RowsAffected(); err != nil || n == 0 {
				return err
			}
			if err := endProductQuestionRelay(tx, id, true); err != nil {
				return err
			}
		}
		if kind == runtimeapi.SnapshotStaffingKind {
			bound, err := snapshotStaffingJobBound(tx, id)
			if err != nil {
				return err
			}
			if bound {
				if n, err := updated.RowsAffected(); err != nil || n == 0 {
					return err
				}
				if err := workflowNotice(tx, project.String, "snapshot-staffing-ended:"+id, "The staffing assessment has no verified result. Its uncertainty remains recorded. Independently eligible work from the saved backlog can continue."); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, project.String)
			}
		}
		if kind == "po_followup" {
			transfer, err := backlogTransferAssessmentBound(tx, source)
			if err != nil {
				return err
			}
			if transfer {
				if n, err := updated.RowsAffected(); err != nil || n == 0 {
					return err
				}
				if err := workflowNotice(tx, project.String, "backlog-transfer-assessment-ended:"+id,
					"The transfer assessment ended without a verified result. Its uncertainty remains recorded. Independently eligible work from the saved backlog can continue."); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, project.String)
			}
			bound, err := independentOutcomeBound(tx, source)
			if err != nil {
				return err
			}
			if bound {
				if recordedStatus != "uncertain" {
					return nil
				}
				var events, pairs int
				if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=?),
					(SELECT count(*) FROM po_independent_outcome_issues WHERE source_id=?)`, source, source).Scan(&events, &pairs); err != nil {
					return err
				}
				message := fmt.Sprintf("Independent parent planning job %s has an uncertain outcome. Its %d delivered child events and %d issue–worker pairs remain reserved. Further planning for this parent is fenced while effects are unresolved.", id, events, pairs)
				return workflowNotice(tx, project.String, "independent-outcome-uncertain:"+id, message)
			}
		}
		if runtimeapi.IsPlanRowDecisionJob(kind) {
			if n, err := updated.RowsAffected(); err != nil || n == 0 {
				return err
			}
			if kind == runtimeapi.PlanRowDecisionKind {
				if err = finishPlanRowReview(tx, id); err != nil {
					return err
				}
			}
			var rowTask string
			if err := tx.QueryRow(`SELECT p.parent_task_id FROM po_plan_row_decisions d JOIN po_assignment_plans p ON p.job_id=d.plan_job_id
				WHERE d.job_id=? OR d.answer_job_id=?`, id, id).Scan(&rowTask); err == nil {
				if err = operatorRootNotice(tx, project.String, rowTask, "The plan row assessment ended without a verified result. It did not dispatch work or change the row."); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return s.reconcileAfterCompletion(tx, project.String)
		}
		if kind == runtimeapi.LocalHoldDecisionReviewKind || kind == runtimeapi.LocalHoldAnswerAssessmentKind {
			if n, err := updated.RowsAffected(); err != nil || n == 0 {
				return err
			}
			text := "Root's decision review ended without a verified result. No operator question was applied. The separate hold decision remains available when its prerequisites are met."
			if kind == runtimeapi.LocalHoldAnswerAssessmentKind {
				text, err = rootHoldAssessmentNotice(tx, id,
					"The project owner's answer assessment ended without a verified result. Your recorded answer remains available. The separate hold decision remains available when its prerequisites are met.",
					"The hold assessment ended without a verified result. The hold remains active.")
				if err != nil {
					return err
				}
			}
			if err = operatorRootNotice(tx, project.String, task.String, text); err != nil {
				return err
			}
			return s.reconcileAfterCompletion(tx, project.String)
		}
		if kind == runtimeapi.ProjectReportDecisionAssessmentKind {
			if n, err := updated.RowsAffected(); err != nil || n == 0 {
				return err
			}
			return operatorRootNotice(tx, project.String, task.String, "Your decision was recorded. The project owner's assessment ended without a verified next step.")
		}
		if kind == "po_review_batch" {
			_, err = tx.Exec(`UPDATE jobs SET diagnostic='Batched review outcome uncertain; ask Root for reconciliation before retrying.' WHERE id IN (SELECT member_id FROM po_review_batch_members WHERE leader_id=?) AND status='pending'`, id)
			if err != nil {
				return err
			}
			if err = s.recordFencedBatchOutcomes(tx, id); err != nil {
				return err
			}
			if project.Valid {
				return s.reconcileProjectWakes(tx, project.String)
			}
			return nil
		} else if kind == "project_report" {
			if err := recordProjectReportIssue(tx, id); err != nil {
				return err
			}
		} else if kind != projectReportRecovery && project.Valid && task.Valid {
			if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=? AND status!='completed'", task.String); err != nil {
				return err
			}
			if rejection := supplementalActionRejection(diagnostic); kind == "assignment" && rejection != "" {
				n, err := updated.RowsAffected()
				if err != nil || n == 0 {
					return err
				}
				corrected, err := s.maybeCorrectSupplementalAction(tx, id, rejection)
				if err != nil {
					return err
				}
				if corrected {
					return s.reconcileProjectWakes(tx, project.String)
				}
			}
			if kind == "po_hold_investigation" {
				if err := recordHoldInvestigationStopped(tx, project.String, id, source); err != nil {
					return err
				}
			} else {
				text, err := blockedNoticeText(tx, task.String)
				if err != nil {
					return err
				}
				if err := workflowNotice(tx, project.String, "blocked:"+id, text); err != nil {
					return err
				}
			}
			if err := s.maybeFollowParent(tx, job{ID: id, Task: task.String, Project: project.String}); err != nil {
				return err
			}
		}
		if project.Valid {
			if err := s.recordIndependentParentSource(tx, id); err != nil {
				return err
			}
			if err := s.reconcileProjectWakes(tx, project.String); err != nil {
				return err
			}
			// Pinned review and fence facts are read after every wake above.
			return s.escalatePreapplyPORejection(tx, id)
		}
		return nil
	})
}

func (s *Service) finish(j job, result runtimeapi.Result) error {
	if j.Kind == "po_review_batch" {
		return s.finishReviewBatch(j, result)
	}
	if j.Request.RetainedCheckoutWork {
		if err := s.write(func(tx *sql.Tx) error { return s.verifyRetainedCheckout(tx, j, false) }); err != nil {
			return s.disposition(j.ID, "uncertain", "Retained checkout custody changed. Inspect the original attempt before any new work.", 0)
		}
		if len(result.Attachments) != 0 {
			return s.complete(j, result, nil, nil, workItemPlanning("retained checkout outputs must remain in the checkout"))
		}
	}

	if reused, err := s.validateWorkspaceReuseMode(j.ID, j.Request.Workspace, true); reused && err != nil {
		return s.disposition(j.ID, "uncertain", "Retained workspace identity or lease changed; inspect before any new run.", 0)
	}
	uploads, err := s.uploadAttachments(s.db, j, result)
	if err != nil {
		if errors.Is(err, errWorkflow) {
			return s.complete(j, result, nil, nil, err)
		}
		return err
	}
	var identity string
	if err := s.db.QueryRow(`SELECT identity FROM workspace_reuse_leases WHERE job_id=?`, j.ID).Scan(&identity); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if j.Request.RetainedCheckoutWork {
		identity = j.Request.RetainedCheckoutIdentity
	}
	files, invalid := readAttachmentsWithIdentity(j.Request.Workspace, uploads, identity)
	return s.complete(j, result, uploads, files, invalid)
}

func (s *Service) projectStopped(id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	var stopped bool
	err := s.db.QueryRow("SELECT stopped FROM projects WHERE id=?", id).Scan(&stopped)
	return stopped, err
}
