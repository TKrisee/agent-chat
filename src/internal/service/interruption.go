package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"errors"
)

type activeRun struct {
	project string
	cancel  context.CancelCauseFunc
}

func (s *Service) registerRun(ctx context.Context, j job) (context.Context, func()) {
	run, cancel := context.WithCancelCause(ctx)
	s.activeMu.Lock()
	s.activeRuns[j.ID] = activeRun{j.Project, cancel}
	s.activeMu.Unlock()
	if j.Project != "" {
		stopped, err := s.projectStopped(j.Project)
		if err != nil {
			cancel(err)
		} else if stopped {
			cancel(runtimeapi.ErrProjectStop)
		}
	}
	return run, func() { s.activeMu.Lock(); delete(s.activeRuns, j.ID); s.activeMu.Unlock(); cancel(nil) }
}
func (s *Service) cancelProject(project string) int {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	n := 0
	for _, a := range s.activeRuns {
		if a.project == project {
			a.cancel(runtimeapi.ErrProjectStop)
			n++
		}
	}
	return n
}
func (s *Service) cancelStoppedRuns() {
	s.activeMu.Lock()
	projects := map[string]bool{}
	for _, a := range s.activeRuns {
		if a.project != "" {
			projects[a.project] = true
		}
	}
	s.activeMu.Unlock()
	for p := range projects {
		stopped, err := s.projectStopped(p)
		if err == nil && stopped {
			s.cancelProject(p)
		}
	}
}
func (s *Service) startGate(ctx context.Context, j job, start func() error) error {
	return s.startGateForAttempt(ctx, j, start, nil)
}

func (s *Service) startGateForAttempt(ctx context.Context, j job, start func() error, callbackEntered *bool) error {
	if j.Kind == "root_backlog" {
		var active bool
		err := s.write(func(tx *sql.Tx) error { var e error; active, e = backlogPlanActive(tx, j.Project); return e })
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if active {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Request.StandingSource != nil {
		if err := s.verifyStandingSourceBeforeStart(j); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, &standingSourceStartBlocked{cause: err})
		}
	}
	if j.Kind == "work" {
		if err := s.write(func(tx *sql.Tx) error {
			bound, ok, err := stalledBacklogSliceCurrent(tx, j)
			if err == nil && bound && !ok {
				return runtimeapi.ErrStartWithheld
			}
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == "po_backlog_plan" {
		if j.Request.BacklogPlan == nil {
			return runtimeapi.ErrStartWithheld
		}
		var ok bool
		err := s.write(func(tx *sql.Tx) error {
			var e error
			if j.Request.BacklogPlan.PreparationOnly {
				_, ok, e = s.stalledBacklogPreparationCurrent(tx, j)
			} else {
				ok, e = backlogSnapshotCurrent(tx, j.Request.BacklogPlan.SnapshotID)
			}
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if plan := j.Request.BacklogPlan; j.Kind == "po_backlog_plan" && plan != nil {
		if err := s.write(func(tx *sql.Tx) error {
			text, err := standingBacklogDirectionContext(tx, plan.SnapshotID)
			if err == nil && text != plan.StandingGuidance {
				return &standingDirectionChanged{}
			}
			return err
		}); err != nil {
			var direction *standingDirectionChanged
			if errors.As(err, &direction) {
				return direction
			}
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Request.StandingSource != nil {
		err := s.write(func(tx *sql.Tx) error {
			_, current, err := standingSourceWorkCurrent(tx, j)
			if err == nil && !current {
				return workItemPlanning("the standing source binding changed immediately before launch")
			}
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, &standingSourceStartBlocked{cause: err})
		}
	}
	if j.Request.RetainedCheckoutWork && callbackEntered != nil && *callbackEntered {
		return runtimeapi.ErrStartWithheld
	}

	if j.Kind == "work" {
		if err := s.write(func(tx *sql.Tx) error { return s.verifyRetainedCheckout(tx, j, true) }); err != nil {
			if errors.Is(err, errWorkflow) || errors.Is(err, errConflict) {
				return errors.Join(runtimeapi.ErrStartWithheld, &retainedCheckoutStartBlocked{err})
			}
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}

	if j.Kind == "po_followup" {
		if err := s.write(func(tx *sql.Tx) error {
			bound, current, err := emptyProductionCorrectionCurrent(tx, j)
			if err == nil && bound && !current {
				return runtimeapi.ErrStartWithheld
			}
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.SnapshotStaffingKind {
		if err := s.write(func(tx *sql.Tx) error {
			current, err := snapshotStaffingRunnable(tx, j.ID)
			if err == nil && !current {
				return runtimeapi.ErrStartWithheld
			}
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if runtimeapi.IsPlanRowDecisionJob(j.Kind) {
		err := s.write(func(tx *sql.Tx) error {
			current, err := scopedPlanDecisionCurrent(tx, j)
			if err != nil {
				return err
			}
			ready, err := planRowDecisionRunnable(tx, j.ID)
			if err == nil && (!current || !ready) {
				return runtimeapi.ErrStartWithheld
			}
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.LocalHoldDecisionReviewKind {
		err := s.write(func(tx *sql.Tx) error {
			_, current, err := s.localHoldDecisionReviewCurrent(tx, j)
			if err == nil && !current {
				return runtimeapi.ErrStartWithheld
			}
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
		err := s.write(func(tx *sql.Tx) error {
			current, err := s.localHoldAnswerAssessmentCurrent(tx, j)
			if err == nil && !current {
				return runtimeapi.ErrStartWithheld
			}
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.ReceiptEvidenceReplyKind {
		if err := s.write(func(tx *sql.Tx) error { _, _, err := currentReceiptEvidenceReply(tx, j); return err }); err != nil {
			if errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
				return &receiptEvidenceStartBlocked{reason: err.Error()}
			}
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.ProjectReportDecisionAssessmentKind {
		if err := s.write(func(tx *sql.Tx) error { return reportDecisionAssessmentCurrent(tx, j) }); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if runtimeapi.IsAcceptedReportFeedback(j.Kind) {
		err := s.write(func(tx *sql.Tx) error {
			current, err := s.acceptedFeedbackCurrent(tx, j)
			if err == nil && !current {
				return runtimeapi.ErrStartWithheld
			}
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Request.BacklogMilestonePublication {
		if err := s.write(func(tx *sql.Tx) error { return s.backlogMilestoneRequestCurrent(tx, j) }); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == runtimeapi.FencedPODirectReceiptKind {
		var withheld bool
		err := s.write(func(tx *sql.Tx) error {
			current, err := s.fencedPODirectReceiptCurrent(tx, j)
			if err != nil {
				return err
			}
			fenced, err := fencedPODirectReceiptFenceCurrent(tx, j.ID)
			if err != nil {
				return err
			}
			withheld = !current || !fenced
			if withheld {
				return s.finishInvalidFencedPODirectReceipt(tx, j.ID)
			}
			return nil
		})
		if err != nil || withheld {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == "po_evidence" {

		var withheld bool
		err := s.write(func(tx *sql.Tx) error {
			bound, valid, err := s.fencedPOEvidenceCurrent(tx, j)
			if err != nil || !bound {
				return err
			}
			if !valid {
				withheld = true
				return blockFencedPOEvidence(tx, j.ID)
			}
			return tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE agent_id=? AND id<>?
				AND status IN ('submitted','running'))`, j.Agent, j.ID).Scan(&withheld)
		})
		if err != nil || withheld {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Kind == "po_hold_investigation" {
		var bound, valid bool
		err := s.write(func(tx *sql.Tx) error { var e error; bound, valid, e = s.fallbackAssessmentCurrent(tx, j); return e })
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && !valid {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Kind == "po_followup" {
		var bound, current bool
		err := s.write(func(tx *sql.Tx) error {
			grouped, fresh, err := planRetirementGroupingCurrent(tx, j)
			if err != nil {
				return err
			}
			if grouped && !fresh {
				return runtimeapi.ErrStartWithheld
			}
			bound, current, err = planRetirementCorrectionCurrent(tx, j)
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && (!current || !j.Request.PlanRetirementOnly) {
			return runtimeapi.ErrStartWithheld
		}
		if j.Request.PlanRetirementOnly && !bound {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Request.AllowTechnicalHoldResolution {
		if j.Kind != "po_hold_investigation" || j.Request.Role != "po" {
			return runtimeapi.ErrStartWithheld
		}
		var current bool
		err := s.write(func(tx *sql.Tx) error {
			var err error
			current, err = s.technicalHoldReviewCurrent(tx, j.Source, j.Task, j.Project, j.Agent, j.ID)
			return err
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if !current {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Request.IndependentParentOutcome && callbackEntered != nil && *callbackEntered {
		return errors.New("independent parent launch callback was already entered")
	}
	if j.Kind == "po_followup" {
		if err := s.write(func(tx *sql.Tx) error {
			bound, valid, err := s.currentCustodyContinuation(tx, j)
			if err != nil {
				return err
			}
			if bound && !valid {
				return runtimeapi.ErrStartWithheld
			}
			current, err := replanParentWakeCurrent(tx, j)
			if err != nil {
				return err
			}
			if !current {
				return runtimeapi.ErrStartWithheld
			}
			bound, valid, err = s.validIndependentParentOutcome(tx, j)
			if err != nil {
				return err
			}
			if bound && !valid {
				return runtimeapi.ErrStartWithheld
			}
			bound, valid, err = s.currentReceiptRetry(tx, j)
			if err != nil {
				return err
			}
			if bound && !valid {
				return runtimeapi.ErrStartWithheld
			}
			return nil
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
	}
	if j.Request.IndependentPOContinuationIsolation {
		var ok bool
		var active int
		if err := s.write(func(tx *sql.Tx) error {
			if err := tx.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id=? AND id<>? AND status IN ('submitted','running')`, j.Agent, j.ID).Scan(&active); err != nil {
				return err
			}
			if active != 0 {
				return nil
			}
			var err error
			ok, err = s.validIndependentPOContinuation(tx, j)
			if err != nil || ok {
				return err
			}
			if _, err = tx.Exec(`UPDATE independent_po_continuation_workspaces SET blocked=1 WHERE job_id=?`, j.ID); err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?`, j.ID)
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if active != 0 || !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Request.IndependentReviewIsolation {
		var ok bool
		var active int
		if err := s.write(func(tx *sql.Tx) error {
			if err := tx.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id=? AND id<>? AND status IN ('submitted','running')`, j.Agent, j.ID).Scan(&active); err != nil {
				return err
			}
			if active != 0 {
				return nil
			}
			var err error
			ok, err = s.validIndependentReview(tx, j)
			if err != nil || ok {
				return err
			}
			if _, err = tx.Exec(`UPDATE independent_review_workspaces SET blocked=1 WHERE job_id=?`, j.ID); err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?`, j.ID)
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if active != 0 {
			return runtimeapi.ErrStartWithheld
		}
		if !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	var clean bool
	var cleanErr error
	if err := s.write(func(tx *sql.Tx) error {
		clean, cleanErr = s.verifyCleanWorkspace(tx, j)
		if clean && cleanErr != nil {
			if callbackEntered != nil && !*callbackEntered {
				handled, err := settleIndependentOutcomeStorageFailure(tx, j, true)
				if handled || err != nil {
					return err
				}
			}
			_, e := tx.Exec(`UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?`, j.ID)
			return e
		}
		return nil
	}); err != nil {
		return errors.Join(runtimeapi.ErrStartWithheld, err)
	}
	if clean && cleanErr != nil {
		return runtimeapi.ErrStartWithheld
	}
	var persistent bool
	var persistentErr error
	if err := s.write(func(tx *sql.Tx) error { persistent, persistentErr = s.verifyPersistentWorkspace(tx, j); return nil }); err != nil {
		return errors.Join(runtimeapi.ErrStartWithheld, err)
	}
	if persistent && persistentErr != nil {
		if err := s.markPersistentWorkspaceFault(j, persistentErr); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		return runtimeapi.ErrStartWithheld
	}
	if j.Kind == "assignment" || j.Kind == "work" {
		var bound, ok bool
		err := s.write(func(tx *sql.Tx) error {
			var e error
			if j.Kind == "assignment" {
				bound, ok, e = directRootAssignmentValid(tx, j)
				if e == nil && (!bound || ok) {
					bound, ok, e = validIsolatedDirectAssignment(tx, j)
				}
			} else {
				bound, ok, e = directRootChildValid(tx, j)
				if e == nil && (!bound || ok) {
					e = tx.QueryRow(`SELECT `+replanChildReady+` FROM jobs replan_worker WHERE replan_worker.id=?`, j.ID).Scan(&ok)
					bound = true
				}
				if e == nil && (!bound || ok) {
					bound, ok, e = isolatedChildAllowed(tx, j)
				}
				if e == nil && (!bound || ok) {
					bound, ok, e = independentOutcomeChildCurrent(tx, j)
				}
			}
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if ctx.Err() != nil {
		return runtimeapi.StartCancellation(ctx)
	}
	hold, err := s.shouldHoldUsageFor(j)
	if err != nil {
		return errors.Join(runtimeapi.ErrStartWithheld, err)
	}
	if hold {
		return runtimeapi.ErrStartWithheld
	}
	if j.Project != "" {
		stopped, err := s.projectStopped(j.Project)
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if stopped {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Kind == "po_followup" || j.Kind == "root_independent_backlog" {
		var bound, ok bool
		err := s.write(func(tx *sql.Tx) error {
			var e error
			bound, ok, e = independentWakeValid(tx, j)
			if e != nil || !ok || !bound || j.Kind != "root_independent_backlog" {
				return e
			}
			var ready bool
			ready, e = independentTargetAvailable(tx, j.Source)
			if e == nil && ready {
				ok = false
			}
			if e == nil && !ready {
				var activePlan bool
				activePlan, e = backlogPlanActive(tx, j.Project)
				if activePlan {
					ok = false
				}
				if e != nil || activePlan {
					return e
				}
				var inherited bool
				inherited, e = independentQueuedInheritedGrant(tx, j.Source)
				if inherited {
					ok = false
				}
			}
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Kind == "po_followup" {
		var bound, ok bool
		err := s.write(func(tx *sql.Tx) error { var e error; bound, ok, e = s.parentAttachmentCorrectionValid(tx, j); return e })
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Request.FastHandoff {
		var ok bool
		err := s.write(func(tx *sql.Tx) error {
			var e error
			_, _, ok, e = validFastHandoff(tx, j.Source, j.Task, j.Project, j.Agent, j.ID)
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Kind == "root_coordination" || j.Kind == "po_coordination" {
		var ok bool
		err := s.write(func(tx *sql.Tx) error {
			var e error
			ok, e = coordinationValid(tx, j.Source, j.Project, j.Task)
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if j.Kind == "work" {
		if err := s.write(func(tx *sql.Tx) error {
			deferred, err := lateSnapshotWorkDeferred(tx, j.ID)
			if err == nil && deferred {
				return runtimeapi.ErrStartWithheld
			}
			return err
		}); err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		var planBound, planOK bool
		err := s.write(func(tx *sql.Tx) error { var e error; planBound, planOK, e = backlogChildCurrent(tx, j.Task); return e })
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if planBound && !planOK {
			return runtimeapi.ErrStartWithheld
		}
		err = s.write(func(tx *sql.Tx) error { return s.verifyWorkerReferencesAtStart(tx, j) })
		if err != nil {
			var invalid invalidWorkerReferenceError
			if errors.As(err, &invalid) {
				return err
			}
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		var bound, valid bool
		err = s.write(func(tx *sql.Tx) error {
			var e error
			bound, valid, e = coordinationChildValid(tx, j.ID, true)
			return e
		})
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if bound && !valid {
			return runtimeapi.ErrStartWithheld
		}
		var fast, ok bool
		err = s.write(func(tx *sql.Tx) error { var e error; fast, ok, e = validFastChild(tx, j.ID); return e })
		if err != nil {
			return errors.Join(runtimeapi.ErrStartWithheld, err)
		}
		if fast && !ok {
			return runtimeapi.ErrStartWithheld
		}
	}
	if callbackEntered != nil {
		*callbackEntered = true
	}
	return start()
}
