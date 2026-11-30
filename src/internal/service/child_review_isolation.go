package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type childReviewExtra struct {
	index  int
	action runtimeapi.Action
}

func ordinaryChildReview(j job, a agent) bool {
	r := j.Request
	return a.Role == "po" && j.Kind == "review" && j.Task != "" && r.Kind == j.Kind &&
		!r.ChildReceiptOnly && !r.ChildHoldReview && !r.ReportOnly && !r.ParentHoldProgressReview && !r.ParentPlanning &&
		!r.FastHandoff && !r.POIntake && !r.LocalHoldSupervisor && !r.POCoordination && len(r.ReviewBatch) == 0
}

func isChildReviewPlanning(action string) bool {
	switch action {
	case "create_worker", "create_one_shot_worker", "queue_work_item":
		return true
	default:
		return false
	}
}

// The receipt core stays on its normal exact source and phase path. These
// optional actions do not supply authority to complete or change that receipt.
func splitOrdinaryChildReview(tx *sql.Tx, j job, a agent, actions []runtimeapi.Action) ([]runtimeapi.Action, []childReviewExtra, error) {
	if !ordinaryChildReview(j, a) || len(actions) < 2 {
		return actions, nil, nil
	}
	var child bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items WHERE child_task_id=?)`, j.Task).Scan(&child); err != nil {
		return nil, nil, err
	}
	if !child {
		return actions, nil, nil
	}
	var core []runtimeapi.Action
	var extras []childReviewExtra
	hasPlanning := false
	for i, action := range actions {
		switch action.Type {
		case "accept_result", "report":
			core = append(core, action)
		case "post_group", "report_progress", "create_worker", "create_one_shot_worker", "queue_work_item":
			hasPlanning = hasPlanning || isChildReviewPlanning(action.Type)
			extras = append(extras, childReviewExtra{index: i, action: action})
		default:
			// Holds, approvals, revision requests, and other authority-changing
			// actions stay on the original whole-result workflow contract.
			return actions, nil, nil
		}
	}
	validCore := len(core) == 2 && core[0].Type == "accept_result" && core[1].Type == "report" && strings.TrimSpace(core[1].Body) != ""
	if !validCore {
		if hasPlanning {
			return nil, nil, &childPlanningConflictError{}
		}
		return actions, nil, nil
	}
	return core, extras, nil
}

func (s *Service) applyChildReviewExtras(tx *sql.Tx, j job, po agent, parent string, extras []childReviewExtra) error {
	parentJob := j
	parentJob.Task = parent
	for _, extra := range extras {
		if _, err := tx.Exec(`SAVEPOINT child_review_extra`); err != nil {
			return err
		}
		status, reason := "applied", ""
		if err := s.applyChildReviewExtra(tx, j, po, parentJob, extra.action); err != nil {
			if !errors.Is(err, errWorkflow) {
				return err
			}
			if _, rollbackErr := tx.Exec(`ROLLBACK TO child_review_extra`); rollbackErr != nil {
				return rollbackErr
			}
			status, reason = "rejected", err.Error()
		}
		if _, err := tx.Exec(`INSERT INTO po_child_review_extras(review_job_id,source_index,action_type,status,reason) VALUES(?,?,?,?,?)`, j.ID, extra.index, extra.action.Type, status, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(`RELEASE child_review_extra`); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applyChildReviewExtra(tx *sql.Tx, j job, po agent, parent job, action runtimeapi.Action) error {
	if isChildReviewPlanning(action.Type) {
		if reason := planRowShapeReason(j.Project, action); reason != "" {
			return fmt.Errorf("%w: %s", errWorkflow, reason)
		}
		if hasPlanMetadata(action) || len(action.ReferenceIDs) != 0 || action.CleanWorkspace {
			return fmt.Errorf("%w: typed plan rows, selected references and clean workspaces require a parent planning turn", errWorkflow)
		}
		if err := parentTaskOwned(tx, parent, po); err != nil {
			return err
		}
		var waiting, direct bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM approvals WHERE task_id=? AND status='pending') OR
			EXISTS(SELECT 1 FROM task_holds WHERE task_id=? AND status='active'),EXISTS(SELECT 1 FROM direct_root_assignments WHERE task_id=?)`, parent.Task, parent.Task, parent.Task).Scan(&waiting, &direct); err != nil {
			return err
		}
		if waiting {
			return fmt.Errorf("%w: parent work awaits an existing hold or approval", errWorkflow)
		}
		if direct {
			current, err := projectPlanCurrent(tx, parent)
			if err != nil {
				return err
			}
			if !current {
				return fmt.Errorf("%w: parent assignment authority changed", errWorkflow)
			}
		}
		if _, err := s.poAssignmentSource(tx, parent, po.ID); err != nil {
			return err
		}
		return s.applyAction(tx, po, parent, action)
	}
	if err := validateRoutinePOCommunication(action); err != nil {
		return err
	}
	if action.Type == "report_progress" {
		return s.reportPOProgress(tx, j, po, action, true, false)
	}
	return s.applyPlanCommunication(tx, j, po, action)
}
