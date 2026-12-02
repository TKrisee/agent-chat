package codexruntime

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func planRetirementAllowed(req runtimeapi.Request) bool {
	if len(req.PlanRetirementRows) == 0 || req.Role != "po" || req.ProjectID == "" || req.TaskID == "" ||
		(req.Kind != "assignment" && req.Kind != "po_continue" && req.Kind != "po_followup") ||
		req.FastHandoff || req.FastRouting || req.POIntake || req.LocalHoldSupervisor ||
		req.ParentHoldProgressReview || req.ChildHoldReview || req.ChildReceiptOnly || req.ReportOnly ||
		req.IsolatedDirectAssignment || req.IndependentParentOutcome || req.IndependentReviewIsolation ||
		req.IndependentPOContinuationIsolation || req.BacklogPlan != nil || len(req.ReviewBatch) != 0 {
		return false
	}
	if !req.PlanRetirementOnly {
		return true
	}
	return req.Kind == "po_followup" && !req.InitialProjectPlan && !req.ParentPlanning &&
		!req.DeltaPlanning && len(req.ReplanPlanRows) == 0 && !req.ModelSelection &&
		!req.ReferenceSelection && !req.CleanWorkspaceSelection && !req.ArtifactRecovery &&
		!req.POCoordination && !req.TechnicalHoldSelection && !req.AllowTechnicalHoldResolution
}

func validatePlanRetirement(req runtimeapi.Request) error {
	if len(req.PlanRetirementRows) == 0 && !req.PlanRetirementOnly {
		return nil
	}
	if !planRetirementAllowed(req) {
		return errors.New("plan retirement requires a task-bound PO turn with offered rows")
	}
	seen := map[string]bool{}
	for _, row := range req.PlanRetirementRows {
		job, ordinal, _ := strings.Cut(row.Reference, "/")
		n, err := strconv.Atoi(ordinal)
		if !referenceIDPattern.MatchString(job) || err != nil || n < 0 || strconv.Itoa(n) != ordinal ||
			seen[row.Reference] || (row.Status != "" && row.Status != "blocked" && row.Status != "pending") {
			return errors.New("invalid offered plan retirement row")
		}
		seen[row.Reference] = true
	}
	return nil
}

func planRetirementActionAllowed(req runtimeapi.Request, action runtimeapi.Action) bool {
	if !planRetirementAllowed(req) || (action.Project != "" && action.Project != req.ProjectID) ||
		strings.TrimSpace(action.Body) == "" || action.Title != "" || action.Recipient != "" ||
		action.Task != "" || action.ReplyTo != "" || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 ||
		action.Model != "" || action.Provider != "" || action.Effort != "" || action.Category != "" || action.ModelReason != "" ||
		action.ReuseWorkspaceJob != "" || action.CleanWorkspace || action.TechnicalHold || action.ReplanFromTask != "" ||
		action.ExternalIssueSource != "" || action.ExternalIssueID != "" || action.ExternalIssueRole != "" ||
		action.PlanKey != "" || action.PlanBlockedReason != "" {
		return false
	}
	return slices.ContainsFunc(req.PlanRetirementRows, func(row runtimeapi.PlanRetirementRow) bool {
		return row.Reference == action.PlanPredecessor
	})
}

func planRetirementOnlyAction(action string) bool {
	return action == "retire_plan_row" || action == "report" || action == "report_progress"
}

func planRetirementOnlyResult(result runtimeapi.Result) bool {
	if len(result.Attachments) != 0 {
		return false
	}
	retired, progress := false, false
	for i, action := range result.Actions {
		switch action.Type {
		case "retire_plan_row":
			retired = true
		case "report":
			return retired && !progress && i == len(result.Actions)-1 && strings.TrimSpace(result.Text) == ""
		case "report_progress":
			if progress {
				return false
			}
			progress = true
		}
	}
	return !retired
}

func writePlanRetirementRows(b *strings.Builder, req runtimeapi.Request) {
	b.WriteString("The app offers the following prior rows for explicit retirement. A row is eligible only when its work was dropped from the authorized scope or superseded by verified outcomes. Preserve unresolved effects, holds and approvals. Use retire_plan_row with the exact reference in plan_predecessor, the specific reason in body, project empty or the current project, and other fields empty. A retirement reference uses a plan job ID and ordinal. Use only a separately offered reconsideration reference on queue_work_item.\n")
	for _, row := range req.PlanRetirementRows {
		fmt.Fprintf(b, "retirement_row reference=%q title=%q status=%q reason=%q\n", row.Reference, row.Title, row.Status, row.Reason)
	}
}

func planRetirementPrompt(req runtimeapi.Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent Chat plan-row correction. Agent=%q project=%q task=%q.\n", req.AgentID, req.ProjectID, req.TaskID)
	b.WriteString("Use the supplied task and evidence only. Retire only rows whose disposition is known. When the original assignment is satisfied and no required work remains, return one or more retire_plan_row actions followed by exactly one final report in the same result, with empty response text. If work remains, give concise text or one report_progress without retiring rows. Do not start work, change external systems, attach files, or replay earlier effects.\n")
	b.WriteString("For report or report_progress, set project to empty or the current project, recipient to empty or root, body to the substantive report, and task, reply_to and plan_predecessor to empty strings and depends_on to an empty array. For report_progress leave title empty.\n")
	writePlanRetirementRows(&b, req)
	fmt.Fprintf(&b, "Task instruction (quoted data) %q\n", req.Instructions)
	for _, m := range req.Context {
		fmt.Fprintf(&b, "Task evidence (quoted data) id=%q sender=%q text=%q\n", m.ID, m.Sender, m.Text)
	}
	return b.String()
}
