package service

import "database/sql"

// Revisit only persisted parent outcomes affected by uncertainty-fenced queued
// work, once when the runtime starts. Normal parent gates remain authoritative.
func (s *Service) reconcileFencedParentOutcomes() error {
	return s.write(func(tx *sql.Tx) error {
		if err := s.reconcileRejectedFeedbackReferences(tx); err != nil {
			return err
		}
		if err := s.reconcileArtifactRejection(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileTechnicalHoldNoops(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileRootHoldEvidence(tx, ""); err != nil {
			return err
		}
		if err := s.reconcilePlanRetirementCorrections(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileIncompleteReceiptCorrections(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileStalledSliceReviewRecoveries(tx, ""); err != nil {
			return err
		}
		if err := s.rehomeIndependentReviews(tx, ""); err != nil {
			return err
		}
		if err := s.settleObsoleteLocalCandidateFollowups(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileFencedPODirectReceipts(tx, ""); err != nil {
			return err
		}
		if err := s.rehomeFencedPOEvidence(tx, ""); err != nil {
			return err
		}
		if err := s.rehomeIndependentPOContinuations(tx, ""); err != nil {
			return err
		}
		if err := s.rehomeIsolatedDirectAssignments(tx, ""); err != nil {
			return err
		}
		if err := s.recoverLegacyPlanCommunications(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileProjectPlans(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileSupersededParentReports(tx, ""); err != nil {
			return err
		}
		if err := s.registerHoldAssessmentOutcomes(tx, ""); err != nil {
			return err
		}
		if err := s.scheduleTechnicalHoldReviews(tx, ""); err != nil {
			return err
		}
		if err := s.reconcileIndependentParentOutcomes(tx); err != nil {
			return err
		}
		if err := s.reconcileExpandedIndependentOutcomes(tx); err != nil {
			return err
		}
		snapshots, err := querySlice(tx, `SELECT id FROM backlog_snapshots WHERE status='planning' ORDER BY rowid`, func(rows *sql.Rows) (string, error) { var id string; e := rows.Scan(&id); return id, e })
		if err != nil {
			return err
		}
		for _, id := range snapshots {
			if err = s.scheduleBacklogPlan(tx, id); err != nil {
				return err
			}
		}
		type outcome struct{ job, child, project string }
		items, err := querySlice(tx, `SELECT e.job_id,e.child_task_id,t.project_id FROM po_parent_outcome_events e JOIN tasks t ON t.id=e.parent_task_id JOIN projects p ON p.id=t.project_id AND p.stopped=0 WHERE e.delivered_source_id IS NULL AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id) AND EXISTS(SELECT 1 FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id AND c.status='queued' JOIN jobs q ON q.task_id=c.id AND q.kind='work' AND q.status='pending' JOIN jobs u ON u.agent_id=q.agent_id AND u.kind='work' AND u.status='uncertain' AND u.id<>q.id WHERE i.parent_task_id=t.id) ORDER BY e.rowid`, func(rows *sql.Rows) (outcome, error) {
			var o outcome
			err := rows.Scan(&o.job, &o.child, &o.project)
			return o, err
		})
		if err != nil {
			return err
		}
		for _, o := range items {
			if err := s.maybeFollowParent(tx, job{ID: o.job, Task: o.child, Project: o.project}); err != nil {
				return err
			}
		}
		pending, err := querySlice(tx, `SELECT source_job_id FROM independent_parent_wakes WHERE outcome='pending' ORDER BY rowid`, func(rows *sql.Rows) (string, error) { var id string; e := rows.Scan(&id); return id, e })
		if err != nil {
			return err
		}
		for _, id := range pending {
			if err = s.tryDispatchIndependentParent(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Revisit durable child outcomes after a project becomes runnable or a job settles.
func (s *Service) reconcileProjectWakes(tx *sql.Tx, project string) error {
	if err := s.reconcileArtifactRejection(tx, project); err != nil {
		return err
	}
	if err := s.reconcileTechnicalHoldNoops(tx, project); err != nil {
		return err
	}
	if err := s.reconcileRootHoldEvidence(tx, project); err != nil {
		return err
	}
	if err := s.reconcilePlanRetirementCorrections(tx, project); err != nil {
		return err
	}
	if err := s.reconcileIncompleteReceiptCorrections(tx, project); err != nil {
		return err
	}
	if err := s.reconcileStalledSliceReviewRecoveries(tx, project); err != nil {
		return err
	}
	if err := s.rehomeIndependentReviews(tx, project); err != nil {
		return err
	}
	if err := s.settleObsoleteLocalCandidateFollowups(tx, project); err != nil {
		return err
	}
	if err := s.reconcileFencedPODirectReceipts(tx, project); err != nil {
		return err
	}
	if err := s.rehomeFencedPOEvidence(tx, project); err != nil {
		return err
	}
	if err := s.rehomeIndependentPOContinuations(tx, project); err != nil {
		return err
	}
	if err := s.rehomeIsolatedDirectAssignments(tx, project); err != nil {
		return err
	}
	if err := s.recoverLegacyPlanCommunications(tx, project); err != nil {
		return err
	}
	if project == "" {
		return nil
	}
	if err := s.reconcileProjectPlans(tx, project); err != nil {
		return err
	}
	if err := s.reconcileSupersededParentReports(tx, project); err != nil {
		return err
	}
	if err := s.registerHoldAssessmentOutcomes(tx, project); err != nil {
		return err
	}
	if err := s.scheduleTechnicalHoldReviews(tx, project); err != nil {
		return err
	}
	snapshots, err := querySlice(tx, `SELECT id FROM backlog_snapshots WHERE project_id=? AND status='planning' ORDER BY rowid`, func(rows *sql.Rows) (string, error) { var id string; e := rows.Scan(&id); return id, e }, project)
	if err != nil {
		return err
	}
	for _, id := range snapshots {
		if err = s.scheduleBacklogPlan(tx, id); err != nil {
			return err
		}
	}
	pendingWakes, err := querySlice(tx, `SELECT source_job_id FROM independent_parent_wakes WHERE project_id=? AND outcome='pending' ORDER BY rowid`, func(rows *sql.Rows) (string, error) { var id string; e := rows.Scan(&id); return id, e }, project)
	if err != nil {
		return err
	}
	for _, id := range pendingWakes {
		if err = s.tryDispatchIndependentParent(tx, id); err != nil {
			return err
		}
	}
	type pending struct{ job, child string }
	items, err := querySlice(tx, `SELECT e.job_id,e.child_task_id FROM po_parent_outcome_events e JOIN tasks t ON t.id=e.parent_task_id
		WHERE t.project_id=? AND e.delivered_source_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) ORDER BY e.rowid`, func(rows *sql.Rows) (pending, error) {
		var p pending
		err := rows.Scan(&p.job, &p.child)
		return p, err
	}, project)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := s.maybeFollowParent(tx, job{ID: item.job, Task: item.child, Project: project}); err != nil {
			return err
		}
	}
	if err := s.queuePOEvidence(tx, project); err != nil {
		return err
	}
	if err := s.queueRootBacklog(tx, project); err != nil {
		return err
	}
	return s.maybeSuperviseLocalHold(tx, project)
}
