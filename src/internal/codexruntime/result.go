package codexruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var referenceIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// The native CLI validates this response shape. jq independently validates and
// extracts the resulting JSON; the Go adapter never parses JSON itself.
const outputSchema = `{"type":"object","additionalProperties":false,"required":["text","actions","attachments"],"properties":{"text":{"type":"string"},"actions":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["type","project","title","body","recipient","task","reply_to","depends_on"],"properties":{"depends_on":{"type":"array","items":{"type":"string"}},"reply_to":{"type":"string"},"type":{"type":"string","enum":["create_project","delegate","stop_project","resume_project","set_project_goal","set_project_goal_status","queue_worker","accept_result","report","report_progress","request_approval","post_group","hold_task","resolve_hold","create_worker","queue_work_item"]},"project":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"task":{"type":"string"},"recipient":{"type":"string","description":"For a final scope delegate, use empty or the exact appointed PO ID; follow the role guide for other actions."}}}},"attachments":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["path","name","media_type"],"properties":{"path":{"type":"string"},"name":{"type":"string"},"media_type":{"type":"string"}}}}}}`

// Workers may report group coordination without receiving orchestration actions.
const workerOutputSchema = `{"type":"object","additionalProperties":false,"required":["text","actions","attachments"],"properties":{"text":{"type":"string"},"actions":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["type","project","title","body","recipient","reply_to","depends_on"],"properties":{"depends_on":{"type":"array","items":{"type":"string"}},"reply_to":{"type":"string"},"type":{"type":"string","enum":["post_group"]},"project":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"recipient":{"type":"string"}}}},"attachments":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["path","name","media_type"],"properties":{"path":{"type":"string"},"name":{"type":"string"},"media_type":{"type":"string"}}}}}}`

var errWorkerAction = errors.New("worker result contains orchestration actions")
var errRoleAction = errors.New("result contains an action outside the recorded role")
var errResultShape = errors.New("native output is not a valid structured result")
var errResultAttachment = errors.New("native output references an invalid workspace attachment")
var errValidationUnavailable = errors.New("native output validator was unavailable")

// actionTypes is the single role allowlist used for new schemas and decoding.
var actionTypes = map[string][]string{
	"root":   {"create_project", "delegate", "delegate_decision", "fast_delegate", "stop_project", "resume_project", "set_project_goal", "set_project_goal_status", "request_approval", "resolve_hold", runtimeapi.RequestProductChoiceAction, "handoff_evidence", "investigate_hold", "answer_po_decision", runtimeapi.ForwardWorkerQuestionAction},
	"po":     {runtimeapi.RequestReceiptRevisionAction, runtimeapi.RequestReceiptEvidenceAction, runtimeapi.RequestProductChoiceAction, runtimeapi.ProductQuestionAction, runtimeapi.ProjectApprovalAssessmentAction, runtimeapi.FulfillSnapshotScopeAction, runtimeapi.TransferSnapshotWorkAction, "queue_worker", "create_worker", "create_one_shot_worker", "queue_work_item", "accept_result", "report", "report_progress", "request_approval", "post_group", "hold_task", "propose_work", "request_root_decision", "request_artifact", "retire_plan_row", runtimeapi.PlanDecisionAction, runtimeapi.ForwardWorkerQuestionAction, runtimeapi.RelayWorkerAnswerAction},
	"worker": {"post_group", "send_operator_previews", "share_with_po"},
}

func actionAllowed(role, action string) bool {
	if action == runtimeapi.RecordStandingGuidanceAction {
		return role == "root"
	}
	for _, allowed := range actionTypes[role] {
		if allowed == action {
			return true
		}
	}
	return false
}

// The service supplies deliberately shared PO progress for the exact held task.
func localHoldDecisionOffered(req runtimeapi.Request) bool {
	if !(req.LocalHoldSupervisor && req.Kind == "task_blocked" || req.Kind == runtimeapi.LocalHoldDecisionReviewKind) || req.Role != "root" || req.AgentID != "root" || req.ProjectID == "" || req.TaskID == "" || len(req.LocalHoldDecisionRefs) == 0 {
		return false
	}
	offered := make(map[string]bool, len(req.LocalHoldDecisionRefs))
	for _, ref := range req.LocalHoldDecisionRefs {
		if !referenceIDPattern.MatchString(ref) || offered[ref] {
			return false
		}
		offered[ref] = true
	}
	for _, message := range req.Context {
		if offered[message.ID] && message.Role == "po" && message.Sender != "" && message.GroupRecipient == "" && strings.TrimSpace(message.Text) != "" {
			delete(offered, message.ID)
		}
	}
	return len(offered) == 0
}

func isolatedPlanningAction(action string) bool {
	return action == "report_progress" || action == "queue_work_item"
}

func coordinationRequestAllowed(req runtimeapi.Request) bool {
	return req.POCoordination && req.Role == "po" && req.ProjectID != "" && req.TaskID != "" && (req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup") && !req.FastHandoff && !req.POIntake && !req.LocalHoldSupervisor && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && !req.ReportOnly && !req.ParentPlanning && len(req.ReviewBatch) == 0
}

func referenceSelectionAllowed(req runtimeapi.Request) bool {
	return req.ReferenceSelection && req.Role == "po" && req.ProjectID != "" && req.TaskID != "" && (req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup") && !req.FastHandoff && !req.POIntake && !req.LocalHoldSupervisor && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && !req.ReportOnly && len(req.ReviewBatch) == 0
}

func initialProjectPlanAllowed(req runtimeapi.Request) bool {
	return req.InitialProjectPlan && req.Role == "po" && (req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup") && req.ProjectID != "" && req.TaskID != "" && !req.FastHandoff && !req.POIntake && !req.LocalHoldSupervisor && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && !req.ReportOnly && len(req.ReviewBatch) == 0
}

// An ordinary PO planning turn may cite offered prior blocked-plan rows. The
// isolated and independent planning modes never receive this capability.
func planPredecessorAllowed(req runtimeapi.Request) bool {
	return len(req.ReplanPlanRows) != 0 && initialProjectPlanAllowed(req) && !req.IsolatedDirectAssignment && !req.IndependentParentOutcome && !req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation
}

// Only the ordinary authenticated Root operator route may bind a delegate to
// the exact prior parent whose blocked plan is reconsidered; the service
// verifies that parent.
func replanFromTaskAllowed(req runtimeapi.Request) bool {
	return req.Role == "root" && req.Kind == "operator_message" && !req.LocalHoldSupervisor && req.BacklogPlan == nil && req.RootFileHandoffProject == ""
}

func artifactRecoveryAllowed(req runtimeapi.Request) bool {
	return req.ArtifactRecovery && initialProjectPlanAllowed(req)
}

func cleanWorkspaceSelectionAllowed(req runtimeapi.Request) bool {
	return req.CleanWorkspaceSelection && req.Role == "po" && req.ProjectID != "" && req.TaskID != "" && (req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup") && !req.FastHandoff && !req.POIntake && !req.LocalHoldSupervisor && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && !req.ReportOnly && len(req.ReviewBatch) == 0
}

// Ordinary child review may carry a proposed planning action alongside the
// receipt decision. Its prompt asks for empty routing fields on work items; any
// that arrive are decoded under workerRoutingAccepted for scoped service
// rejection and never change an existing worker's model or provider.
func reviewPlanningMetadataAllowed(req runtimeapi.Request) bool {
	return req.Role == "po" && req.Kind == "review" && req.ProjectID != "" && req.TaskID != "" && req.ModelSelection && !req.IndependentReviewIsolation && !req.FastHandoff && !req.POIntake && !req.POCoordination && !req.LocalHoldSupervisor && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && !req.ParentPlanning && !req.ReportOnly && len(req.ReviewBatch) == 0
}

// workerRoutingOffered reports whether the strict action schema offers, and
// therefore requires, model, provider and effort. The action item schema is
// shared by every action type, so the fields appear on each row the schema
// allows; workerRoutingAccepted derives the decoder rule from this predicate.
func workerRoutingOffered(req runtimeapi.Request) bool {
	return req.Role == "po" && req.ModelSelection
}

// workerRoutingAccepted reports whether a decoded action may carry a non-empty
// model, provider or effort. New workers use them. A queue_work_item the schema
// offers keeps them so the service can reject that row with its own reason (a
// blocked plan row, a rejected review extra, or a PO planning correction)
// instead of the decoder discarding every row in the result. They never change
// an existing worker's configuration.
func workerRoutingAccepted(req runtimeapi.Request, action string) bool {
	if !workerRoutingOffered(req) {
		return false
	}
	switch action {
	case "create_worker", "create_one_shot_worker":
		return true
	case "queue_work_item":
		return schemaActionOffered(req, action)
	}
	return false
}

// flatMetadataReaders lists, for each optional metadata flat field, the action
// types whose handlers read it. These fields only label a work row: none
// selects a worker, model, provider, workspace, reference, prerequisite,
// predecessor or replan, and none chooses between the plan and direct paths.
// The strict schema requires every offered field on every row, so a row of
// another type can carry a stray copy. request_artifact rows are normalized
// separately by artifactRequestIgnoredColumns.
var flatMetadataReaders = map[string][]string{
	"technical_hold":        {"hold_task"},
	"category":              {"queue_work_item"},
	"model_reason":          {"queue_work_item"},
	"external_issue_source": {"queue_work_item"},
	"external_issue_id":     {"queue_work_item"},
	"external_issue_role":   {"queue_work_item"},
}

// artifactRequestIgnoredColumns lists the extracted columns a request_artifact
// never reads: depends_on, category, model_reason, reuse_workspace_job, the
// tracker identity and plan_blocked_reason. The strict schema requires them on
// every row, so a copy from the companion work row is cleared instead of
// failing the result. Its plan_key already selects the plan path, and the
// project, recipient, task, reply_to, body and references stay strict.
var artifactRequestIgnoredColumns = []int{7, 9, 10, 13, 15, 16, 17, 19}

// flatMetadataOffered reports whether newJobSchema offers, and so requires,
// field on every action row of an ordinary request. It derives from the same
// predicates the schema builder uses: workerRoutingOffered adds category and
// model_reason, and initialProjectPlanAllowed adds the tracker fields.
func flatMetadataOffered(req runtimeapi.Request, field string) bool {
	switch field {
	case "technical_hold":
		return technicalHoldSelectionAllowed(req)
	case "category", "model_reason":
		return workerRoutingOffered(req)
	case "external_issue_source", "external_issue_id", "external_issue_role":
		return initialProjectPlanAllowed(req)
	}
	return false
}

// strayMetadataIgnored reports whether a non-empty optional metadata field on
// a row is a strict-mode artifact that the decoder clears: the schema offered
// it and the row's handler never reads it, so the cleared row is the one the
// model would have produced by leaving the field empty.
func strayMetadataIgnored(req runtimeapi.Request, action, field string) bool {
	readers, ok := flatMetadataReaders[field]
	return ok && flatMetadataOffered(req, field) && !slices.Contains(readers, action)
}

// flatMetadataColumns maps extracted action columns to their fields.
var flatMetadataColumns = map[int]string{9: "category", 10: "model_reason", 15: "external_issue_source", 16: "external_issue_id", 17: "external_issue_role"}

// addRequiredStringProperty adds one strict string field to the action item.
func addRequiredStringProperty(schema, name string) string {
	const start = `"required":["type","project","title","body","recipient","task","reply_to","depends_on"`
	i := strings.Index(schema, start)
	if i < 0 {
		return schema
	}
	j := strings.Index(schema[i:], "]") + i
	schema = schema[:j] + `,"` + name + `"` + schema[j:]
	return strings.Replace(schema, `"depends_on":{"type":"array"`, `"`+name+`":{"type":"string"},"depends_on":{"type":"array"`, 1)
}

func technicalHoldSelectionAllowed(req runtimeapi.Request) bool {
	return req.TechnicalHoldSelection && req.Role == "po" && req.ProjectID != "" && req.TaskID != "" && (req.Kind == "assignment" || req.Kind == "po_continue" || req.Kind == "po_followup" || req.Kind == "review") && !req.FastHandoff && !req.POIntake && !req.ChildReceiptOnly && !req.ChildHoldReview && !req.ParentHoldProgressReview && !req.ReportOnly && !req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation && !req.IndependentParentOutcome && !req.IsolatedDirectAssignment && len(req.ReviewBatch) == 0
}
func technicalHoldResolutionAllowed(req runtimeapi.Request) bool {
	return req.AllowTechnicalHoldResolution && req.Role == "po" && req.Kind == "po_hold_investigation" && req.ProjectID != "" && req.TaskID != "" && !req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation && !req.IndependentParentOutcome && !req.IsolatedDirectAssignment && !req.FastHandoff && !req.ChildReceiptOnly && !req.ReportOnly && len(req.ReviewBatch) == 0
}

func newJobSchema(req runtimeapi.Request) string {
	if contract, ok := runtimeapi.NativeActionContract(req); ok {
		return contract.OutputSchema()
	}
	if contract, ok := mixedDelegationFor(req); ok {
		return flatPOReportTaskSchema(req, mixedDelegationSchema(req, contract))
	}
	return flatPOReportTaskSchema(req, legacyJobSchema(req))
}

func legacyJobSchema(req runtimeapi.Request) string {
	if req.LocalCandidateWork || req.StandingSource != nil || req.RetainedCheckoutWork {
		return strings.Replace(workerOutputSchema, `"actions":{"type":"array","items":`, `"actions":{"type":"array","maxItems":0,"items":`, 1)
	}
	if req.LocalCandidateIntake {
		return localCandidateIntakeSchema(req.ProjectID)
	}
	if req.Role == "po" && req.Kind == runtimeapi.SnapshotStaffingKind {
		return snapshotStaffingSchema(req.ProjectID)
	}
	if req.Kind == runtimeapi.BacklogPlanKind {
		return backlogPlanSelectorSchema(req)
	}
	schema, oldEnum := outputSchema, `"enum":["create_project","delegate","stop_project","resume_project","set_project_goal","set_project_goal_status","queue_worker","accept_result","report","report_progress","request_approval","post_group","hold_task","resolve_hold","create_worker","queue_work_item"]`
	if req.Kind == runtimeapi.RootProductChoiceAnswerKind {
		schema = strings.Replace(schema, `"attachments":{"type":"array","items":`, `"attachments":{"type":"array","maxItems":0,"items":`, 1)
	}
	if req.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
		schema = strings.Replace(schema, `"text":{"type":"string"}`, `"text":{"type":"string","minLength":1}`, 1)
	}
	if schemaActionOffered(req, runtimeapi.RequestProductChoiceAction) || runtimeapi.ProductQuestionAllowed(req) {
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"product_choice":{"anyOf":[{"type":"null"},{"type":"object","additionalProperties":false,"required":["mode","min_selections","max_selections","options"],"properties":{"mode":{"type":"string","enum":["single","multiple"]},"min_selections":{"type":"integer"},"max_selections":{"type":"integer"},"options":{"type":"array","minItems":2,"maxItems":12,"items":{"type":"object","additionalProperties":false,"required":["id","label"],"properties":{"id":{"type":"string"},"label":{"type":"string"}}}}}}]},"depends_on":{"type":"array"`, 1)
	}
	if runtimeapi.IsAcceptedReportFeedback(req.Kind) {
		schema = strings.Replace(schema, `"attachments":{"type":"array","items":`, `"attachments":{"type":"array","maxItems":0,"items":`, 1)
		schema = strings.Replace(schema, `"text":{"type":"string"}`, `"text":{"type":"string","minLength":1}`, 1)
	}
	if req.Kind == runtimeapi.AcceptedReportFeedbackKind {
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"reference_ids":{"type":"array","minItems":1,"maxItems":32,"items":{"type":"string"}},"depends_on":{"type":"array","maxItems":0`, 1)
		schema = strings.Replace(schema, `"reply_to","depends_on"]`, `"reply_to","depends_on","reference_ids"]`, 1)
	}
	if req.Kind == runtimeapi.LocalHoldDecisionReviewKind {
		for _, field := range []string{"text", "task"} {
			schema = strings.Replace(schema, `"`+field+`":{"type":"string"}`, `"`+field+`":{"type":"string","enum":[""]}`, 1)
		}
		schema = strings.Replace(schema, `"project":{"type":"string"}`, `"project":{"type":"string","enum":[`+strconv.Quote(req.ProjectID)+`]}`, 1)
		schema = strings.Replace(schema, `"recipient":{"type":"string",`, `"recipient":{"type":"string","enum":["","operator"],`, 1)
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"depends_on":{"type":"array","maxItems":0`, 1)
		if len(req.LocalHoldDecisionRefs) == 1 {
			schema = strings.Replace(schema, `"reply_to":{"type":"string"}`, `"reply_to":{"type":"string","enum":[`+strconv.Quote(req.LocalHoldDecisionRefs[0])+`]}`, 1)
		}
	}
	if req.IsolatedOperatorIntake {
		for _, field := range []string{"title", "body", "task", "reply_to"} {
			schema = strings.Replace(schema, `"`+field+`":{"type":"string"}`, `"`+field+`":{"type":"string","enum":[""]}`, 1)
		}
		if len(req.LocalCandidateIssueKeys) == 0 {
			schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"depends_on":{"type":"array","maxItems":0`, 1)
		} else {
			schema = addRequiredStringProperty(schema, "plan_key")
			schema = strings.Replace(schema, `"project":{"type":"string"}`,
				`"project":{"type":"string","enum":[`+strconv.Quote(req.ProjectID)+`]}`, 1)
		}
	}
	if req.PlanRetirementOnly {
		for _, field := range []string{"task", "reply_to"} {
			schema = strings.Replace(schema, `"`+field+`":{"type":"string"}`, `"`+field+`":{"type":"string","enum":[""]}`, 1)
		}
	}
	if req.Role == "po" && !req.IsolatedDirectAssignment && !runtimeapi.IsAcceptedReportFeedback(req.Kind) {
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"reuse_workspace_job":{"type":"string"},"depends_on":{"type":"array"`, 1)
		schema = strings.Replace(schema, `"reply_to","depends_on"]`, `"reply_to","depends_on","reuse_workspace_job"]`, 1)
	}
	if req.IsolatedOperatorIntake && len(req.LocalCandidateReportIDs) != 0 {
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"reference_ids":{"type":"array","minItems":1,"maxItems":32,"items":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"}},"depends_on":{"type":"array"`, 1)
		if len(req.LocalCandidateIssueKeys) == 0 {
			schema = strings.Replace(schema, `"reply_to","depends_on"]`, `"reply_to","depends_on","reference_ids"]`, 1)
		} else {
			schema = strings.Replace(schema, `"reply_to","depends_on","plan_key"]`, `"reply_to","depends_on","plan_key","reference_ids"]`, 1)
			schema = strings.Replace(schema, `"reference_ids":{"type":"array","minItems":1`, `"reference_ids":{"type":"array","minItems":0`, 1)
		}

	}
	if referenceSelectionAllowed(req) || len(req.ReceiptEvidenceFiles) > 0 {
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"reference_ids":{"type":"array","maxItems":32,"items":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"}},"depends_on":{"type":"array"`, 1)
		schema = strings.Replace(schema, `"reply_to","depends_on","reuse_workspace_job"]`, `"reply_to","depends_on","reuse_workspace_job","reference_ids"]`, 1)
	}
	if req.RootFileHandoffProject != "" {
		schema = strings.Replace(schema, `"project":{"type":"string"}`, `"project":{"type":"string","enum":[`+strconv.Quote(req.RootFileHandoffProject)+`]}`, 1)
		schema = strings.Replace(schema, `"actions":{"type":"array","items":`, `"actions":{"type":"array","maxItems":1,"items":`, 1)
		schema = strings.Replace(schema, `"attachments":{"type":"array","items":`, `"attachments":{"type":"array","maxItems":0,"items":`, 1)
		schema = strings.Replace(schema, `"recipient":{"type":"string","description":"For a final scope delegate, use empty or the exact appointed PO ID; follow the role guide for other actions."}`, `"recipient":{"type":"string"}`, 1)
		for _, field := range []string{"title", "recipient", "task", "reply_to"} {
			schema = strings.Replace(schema, `"`+field+`":{"type":"string"}`, `"`+field+`":{"type":"string","enum":[""]}`, 1)
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"reference_ids":{"type":"array","minItems":1,"maxItems":32,"items":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"}},"depends_on":{"type":"array","maxItems":0`, 1)
		schema = strings.Replace(schema, `"reply_to","depends_on"]`, `"reply_to","depends_on","reference_ids"]`, 1)
	}
	if runtimeapi.IsPlanRowDecisionJob(req.Kind) {
		blank := []string{"task", "reply_to", "reuse_workspace_job"}
		if req.Kind == runtimeapi.PlanRowAnswerKind {
			blank = append(blank, "title", "body", "recipient")
		}
		for _, field := range blank {
			schema = strings.Replace(schema, `"`+field+`":{"type":"string"}`, `"`+field+`":{"type":"string","enum":[""]}`, 1)
		}
		if req.Kind == runtimeapi.PlanRowDecisionKind {
			schema = strings.Replace(schema, `"recipient":{"type":"string"}`, `"recipient":{"type":"string","enum":["","operator"]}`, 1)
		}
		schema = strings.Replace(schema, `"project":{"type":"string"}`, `"project":{"type":"string","enum":[`+strconv.Quote(req.ProjectID)+`]}`, 1)
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"depends_on":{"type":"array","maxItems":0`, 1)
	}
	if req.Role == "worker" {
		schema, oldEnum = workerOutputSchema, `"enum":["post_group"]`
	}
	if workerRoutingOffered(req) {
		required := `"required":["type","project","title","body","recipient","task","reply_to","depends_on","reuse_workspace_job"]`
		if referenceSelectionAllowed(req) {
			required = `"required":["type","project","title","body","recipient","task","reply_to","depends_on","reuse_workspace_job","reference_ids"]`
		}
		schema = strings.Replace(schema, required, strings.TrimSuffix(required, `]`)+`,"model","category","model_reason","provider","effort"]`, 1)
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"effort":{"type":"string"},"provider":{"type":"string"},"model":{"type":"string"},"category":{"type":"string","enum":["","reasoning","implementation","precise_edits","research","routine_checks"]},"model_reason":{"type":"string"},"depends_on":{"type":"array"`, 1)
	}
	if initialProjectPlanAllowed(req) {
		const start = `"required":["type","project","title","body","recipient","task","reply_to","depends_on"`
		i := strings.Index(schema, start)
		if i >= 0 {
			j := strings.Index(schema[i:], "]") + i
			schema = schema[:j] + `,"external_issue_source","external_issue_id","external_issue_role","plan_key","plan_blocked_reason"` + schema[j:]
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"external_issue_source":{"type":"string"},"external_issue_id":{"type":"string"},"external_issue_role":{"type":"string"},"plan_key":{"type":"string"},"plan_blocked_reason":{"type":"string"},"depends_on":{"type":"array"`, 1)
	}
	if initialProjectPlanAllowed(req) && !req.IsolatedDirectAssignment && !req.IndependentParentOutcome {
		schema = addRequiredStringProperty(schema, "saved_snapshot_id")
		schema = addRequiredStringProperty(schema, "saved_snapshot_revision")
		schema = addRequiredStringProperty(schema, "saved_snapshot_evidence")
		schema = addRequiredStringProperty(schema, "saved_snapshot_identity")
		schema = addRequiredStringProperty(schema, "saved_snapshot_criteria")
		schema = strings.Replace(schema, `"saved_snapshot_evidence":{"type":"string"}`,
			`"saved_snapshot_evidence":{"type":"string","enum":["","implementation","validation"]}`, 1)
	}
	if initialProjectPlanAllowed(req) && runtimeapi.ProductQuestionAllowed(req) {
		schema = addRequiredStringProperty(schema, "independent_product_report_id")
	}
	if schemaActionOffered(req, runtimeapi.PlanDecisionAction) {
		schema = addRequiredStringProperty(schema, "plan_decision_evidence")
		schema = strings.Replace(schema, `"plan_decision_evidence":{"type":"string"}`,
			`"plan_decision_evidence":{"type":"string","enum":["","visual"]}`, 1)
	}
	if planPredecessorAllowed(req) || planRetirementAllowed(req) {
		schema = addRequiredStringProperty(schema, "plan_predecessor")
	}
	if replanFromTaskAllowed(req) {
		schema = addRequiredStringProperty(schema, "replan_from_task")
	}
	if req.IndependentParentOutcome {
		const start = `"required":["type","project","title","body","recipient","task","reply_to","depends_on"`
		i := strings.Index(schema, start)
		if i >= 0 {
			j := strings.Index(schema[i:], "]") + i
			schema = schema[:j] + `,"external_issue_source","external_issue_id","external_issue_role"` + schema[j:]
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"external_issue_source":{"type":"string"},"external_issue_id":{"type":"string"},"external_issue_role":{"type":"string"},"depends_on":{"type":"array"`, 1)
	}
	if cleanWorkspaceSelectionAllowed(req) {
		const start = `"required":["type","project","title","body","recipient","task","reply_to","depends_on"`
		i := strings.Index(schema, start)
		if i >= 0 {
			j := strings.Index(schema[i:], "]") + i
			schema = schema[:j] + `,"clean_workspace"` + schema[j:]
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"clean_workspace":{"type":"boolean"},"depends_on":{"type":"array"`, 1)
	}
	if technicalHoldSelectionAllowed(req) {
		const start = `"required":["type","project","title","body","recipient","task","reply_to","depends_on"`
		i := strings.Index(schema, start)
		if i >= 0 {
			j := strings.Index(schema[i:], "]") + i
			schema = schema[:j] + `,"technical_hold"` + schema[j:]
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, `"technical_hold":{"type":"boolean"},"depends_on":{"type":"array"`, 1)
	}
	allowed := make([]string, 0)
	for _, action := range actionTypes[req.Role] {
		if action != runtimeapi.RequestReceiptRevisionAction && schemaActionOffered(req, action) {
			allowed = append(allowed, `"`+action+`"`)
		}
	}
	if technicalHoldResolutionAllowed(req) {
		allowed = append(allowed, `"resolve_hold"`)
	}
	if req.PODecisionAssignment || req.CorrectionPreapplyReport || runtimeapi.IsPlanRowDecisionJob(req.Kind) || len(req.ReviewBatch) > 0 || req.FastHandoff || req.IndependentParentOutcome || req.IsolatedDirectAssignment || req.PlanRetirementOnly || req.Kind == runtimeapi.LocalHoldDecisionReviewKind || req.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
		schema = strings.Replace(schema, `"attachments":{"type":"array","items":`, `"attachments":{"type":"array","maxItems":0,"items":`, 1)
	}
	if rootReportPublication(req) || req.Kind == runtimeapi.ProjectReportDecisionAssessmentKind || (req.Kind == "root_backlog" || req.Kind == "root_independent_backlog") || req.Kind == "root_coordination" || req.Kind == "po_coordination" || req.Kind == "po_hold_investigation" || req.Kind == "po_uncertain_evidence" {
		schema = strings.Replace(schema, `"attachments":{"type":"array","items":`, `"attachments":{"type":"array","maxItems":0,"items":`, 1)
	}
	if len(allowed) == 0 {
		schema = strings.Replace(schema, `"actions":{"type":"array","items":`, `"actions":{"type":"array","maxItems":0,"items":`, 1)
		return schema
	}
	if req.Kind == runtimeapi.AcceptedReportFeedbackKind || rootReportPublication(req) || req.PODecisionAssignment || req.IsolatedOperatorIntake || runtimeapi.IsPlanRowDecisionJob(req.Kind) || technicalHoldResolutionAllowed(req) || req.POIntake || req.FastHandoff || req.Kind == runtimeapi.LocalHoldDecisionReviewKind || req.Kind == "root_coordination" || req.Kind == "po_coordination" || (req.Role == "root" && (req.Kind == "task_blocked" || (req.Kind == "root_backlog" || req.Kind == "root_independent_backlog"))) || (req.Role == "worker" && req.Kind == "operator_message") {
		schema = strings.Replace(schema, `"actions":{"type":"array","items":`, `"actions":{"type":"array","maxItems":`+strconv.Itoa(max(1, len(req.LocalCandidateIssueKeys)))+`,"items":`, 1)
	}
	if schemaActionOffered(req, runtimeapi.RequestProductChoiceAction) || runtimeapi.ProductQuestionAllowed(req) {
		first := strings.Index(schema, `"required":["type","project"`)
		if first >= 0 {
			last := first + strings.Index(schema[first:], "]")
			schema = schema[:last] + `,"product_choice"` + schema[last:]
		}
	}
	if req.RetainedCheckoutApproval {
		first := strings.Index(schema, `"required":["type","project"`)
		last := first + strings.Index(schema[first:], "]")
		schema = schema[:last] + `,"retained_checkout"` + schema[last:]
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`, retainedCheckoutScopeSchema+`,"depends_on":{"type":"array"`, 1)
	}
	if req.Role == "worker" && req.Kind == "operator_message" && len(req.SupplementalEvidenceOffers) > 0 {
		schema = strings.Replace(schema, `"reply_to","depends_on"]`, `"reply_to","depends_on","plan_key"]`, 1)
		choices := []string{strconv.Quote("")}
		for _, offer := range req.SupplementalEvidenceOffers {
			choices = append(choices, strconv.Quote(offer.Key))
		}
		schema = strings.Replace(schema, `"depends_on":{"type":"array"`,
			`"plan_key":{"type":"string","enum":[`+strings.Join(choices, ",")+`]},"depends_on":{"type":"array"`, 1)
	}

	return strings.Replace(schema, oldEnum, `"enum":[`+strings.Join(allowed, ",")+`]`, 1)
}

// schemaActionOffered reports whether the action type enum of the job schema
// includes action for this request.
func schemaActionOffered(req runtimeapi.Request, action string) bool {
	if action == runtimeapi.RecordStandingGuidanceAction {
		_, valid := standingGuidanceOrigin(req)
		return valid
	}
	if action == runtimeapi.RequestReceiptRevisionAction {
		return receiptRevisionOffered(req)
	}
	if recoveredStalledReceiptReview(req) {
		return action == "accept_result" || action == "report" ||
			action == "report_progress" && req.StalledReceiptRecovery == runtimeapi.StalledReceiptRecoveryStandard
	}

	if action == runtimeapi.RequestReceiptEvidenceAction {
		return req.Role == "po" && req.Kind == "review" && req.IndependentReviewIsolation && len(req.ReceiptEvidenceFiles) > 0
	}

	if !directRootParentActionAllowed(req, action) {
		return false
	}
	if runtimeapi.IsAcceptedReportFeedback(req.Kind) {
		return req.Kind == runtimeapi.AcceptedReportFeedbackKind && req.Role == "po" && req.ProjectID != "" && req.TaskID == "" && action == runtimeapi.RequestProductChoiceAction
	}

	if req.LocalCandidateWork || req.StandingSource != nil || req.RetainedCheckoutWork {
		return false
	}
	if req.LocalCandidateIntake {
		return action == "delegate"
	}
	if rootReportPublication(req) {
		return !req.ProjectReportDecisionRecorded && (action == "request_approval" || action == runtimeapi.RequestProductChoiceAction)
	}
	if req.Kind == runtimeapi.RootProductChoiceAnswerKind || req.Kind == runtimeapi.ProjectReportDecisionAssessmentKind {
		return false
	}
	if action == runtimeapi.RequestProductChoiceAction {
		return req.Role == "root" && req.Kind == "operator_message" && req.TaskID == "" && req.RootFileHandoffProject == "" &&
			!req.IsolatedOperatorIntake && !req.CorrectionPreapplyReport && !req.LocalHoldSupervisor
	}
	if req.PODecisionAssignment {
		return req.PODecisionActionAllowed(action)
	}
	if req.RootFileHandoffProject != "" {
		return req.Role == "root" && req.Kind == "operator_message" && action == "handoff_evidence"
	}
	if action == "delegate_decision" {
		return req.Role == "root" && req.Kind == "operator_message" && req.TaskID == "" &&
			!req.IsolatedOperatorIntake && !req.CorrectionPreapplyReport && !req.LocalHoldSupervisor
	}
	if action == runtimeapi.ProductQuestionAction {
		return runtimeapi.ProductQuestionAllowed(req)
	}

	if req.ProjectApprovalAnswer || action == runtimeapi.ProjectApprovalAssessmentAction {
		return action == runtimeapi.ProjectApprovalAssessmentAction && runtimeapi.ProjectApprovalAssessmentAllowed(req)
	}

	if runtimeapi.WorkerQuestionConversation(req.Kind) || action == runtimeapi.ForwardWorkerQuestionAction || action == runtimeapi.RelayWorkerAnswerAction {
		return runtimeapi.WorkerQuestionActionAllowed(req, action)
	}
	if action == runtimeapi.FulfillSnapshotScopeAction {
		return runtimeapi.SnapshotFulfillmentAllowed(req)
	}
	if action == runtimeapi.TransferSnapshotWorkAction {
		return runtimeapi.SnapshotTransferAllowed(req)
	}
	if req.IsolatedOperatorIntake {
		return action == "queue_work_item"
	}
	if req.CorrectionPreapplyReport || req.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
		return false
	}
	if req.Kind == runtimeapi.PlanRowAnswerKind {
		return req.PlanRowAnswerAuthorized && action == "queue_work_item"
	}
	if action == runtimeapi.PlanDecisionAction {
		return initialProjectPlanAllowed(req) && !req.IsolatedDirectAssignment && !req.IndependentParentOutcome &&
			!req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation && !req.PlanRetirementOnly
	}
	if req.Kind == runtimeapi.PlanRowDecisionKind {
		return action == "request_approval"
	}
	if req.Kind == runtimeapi.LocalHoldDecisionReviewKind {
		return action == "request_approval" && localHoldDecisionOffered(req)
	}
	ok := true
	switch {
	case req.PlanRetirementOnly:
		ok = planRetirementAllowed(req) && planRetirementOnlyAction(action)
	case action == "retire_plan_row":
		ok = planRetirementAllowed(req)
	case req.IndependentParentOutcome || req.IsolatedDirectAssignment:
		ok = isolatedPlanningAction(action)
	case retiredScopeTurn(req.Kind):
		ok = false
	case req.FastHandoff:
		ok = action == "queue_work_item"
	case req.Kind == "root_coordination":
		ok = req.Role == "root" && action == "answer_po_decision"
	case req.Kind == "po_coordination":
		ok = req.Role == "po" && action == "queue_work_item"
	case action == "answer_po_decision":
		ok = false
	case action == "request_root_decision":
		ok = coordinationRequestAllowed(req)
	case action == "request_artifact":
		ok = artifactRecoveryAllowed(req)
	case len(req.ReviewBatch) > 0:
		ok = action == "accept_result" || action == "report" || action == "hold_task" || action == "request_approval"
	case req.BlockedParentReceiptReview:
		ok = action == "accept_result" || action == "report" || action == "report_progress"
	case req.IndependentReviewIsolation && req.Kind == "review":
		ok = action == "accept_result" || action == "report" || action == "report_progress" || action == "hold_task" || action == "request_approval"
	case req.POIntake:
		ok = action == "propose_work"
	case action == "propose_work":
		ok = false
	case req.LocalHoldSupervisor:
		ok = action == "delegate" || action == "investigate_hold" || (action == "request_approval" && localHoldDecisionOffered(req))
	case action == "investigate_hold":
		ok = false
	case req.ParentHoldProgressReview:
		ok = action == "hold_task" || action == "report_progress"
	case req.ChildHoldReview:
		ok = action == "accept_result" || action == "report" || action == "report_progress" || action == "hold_task"
	case req.ChildReceiptOnly:
		ok = action == "accept_result" || action == "report" || action == "report_progress"
	case req.ReportOnly:
		ok = action == "report"
	case req.ParentPlanning:
		ok = action != "accept_result"
	case req.Kind == "project_message" || req.Kind == "approval_denied" || req.Kind == "po_evidence" || req.Kind == "po_hold_investigation" || req.Kind == "po_uncertain_evidence" || req.Kind == "project_report_recovery":
		ok = false
	case req.Role == "worker" && req.Kind == "operator_message":
		ok = action == "share_with_po"
	case req.Role == "worker" && req.Kind != "work":
		ok = false
	case action == "share_with_po":
		ok = false
	case req.Role == "worker" && action == "send_operator_previews":
		ok = req.OperatorPreviews
	case req.Role == "po" && req.Kind == "operator_message":
		ok = action == "request_approval"
	case req.Role == "root" && (req.Kind == "root_backlog" || req.Kind == "root_independent_backlog"):
		ok = action == "delegate"
	case req.Role == "root" && req.Kind == "task_blocked":
		ok = action == "resolve_hold" || action == "request_approval"
	case req.Role == "root" && req.Kind == "operator_message":
		ok = (action != "resolve_hold" || req.AllowOperatorResolveHold) && (action != "fast_delegate" || req.FastRouting)
	case req.Role == "root" && req.Kind != "operator_message" && req.Kind != "approval_approved":
		ok = action == "request_approval"
	case action == "handoff_evidence":
		ok = false
	}
	return ok
}

const extractFilter = `
 def exact($keys): type == "object" and (keys | sort) == ($keys | sort);
 def strings_for($keys): . as $v | all($keys[]; ($v[.] | type) == "string");
 if ((exact(["text","actions","attachments"]) or ($worker=="yes" and exact(["text","attachments"]))) and (.text|type)=="string" and ((has("actions") and (.actions|type)=="array") or ($worker=="yes" and (has("actions")|not))) and (.attachments|type)=="array" and
     all((.actions // [])[]; ((keys - ["type","project","title","body","recipient","task","reply_to","depends_on","model","category","model_reason","provider","effort","reuse_workspace_job","reference_ids","external_issue_source","external_issue_id","external_issue_role","plan_key","plan_blocked_reason","clean_workspace","technical_hold","replan_from_task","plan_predecessor","plan_decision_evidence","saved_snapshot_id","saved_snapshot_revision","saved_snapshot_evidence","saved_snapshot_identity","saved_snapshot_criteria","product_choice","independent_product_report_id","retained_checkout"]) == []) and (. as $v | all(["external_issue_source","external_issue_id","external_issue_role","plan_key","plan_blocked_reason","replan_from_task","plan_predecessor","plan_decision_evidence","saved_snapshot_id","saved_snapshot_revision","saved_snapshot_evidence","saved_snapshot_identity","saved_snapshot_criteria","independent_product_report_id"][]; . as $k | ($v|has($k)|not) or ($v[$k]|type)=="string")) and ((has("clean_workspace")|not) or (.clean_workspace|type)=="boolean") and ((has("technical_hold")|not) or (.technical_hold|type)=="boolean") and ((.retained_checkout|type)=="null" or (.retained_checkout | (type=="object" and keys==["accepted_report","relative_path","source_job","worker"] and all(.[];type=="string")))) and ((.product_choice // null)==null or (.product_choice |
 (type=="object" and (keys==["max_selections","min_selections","mode","options"]) and
 (.mode|type=="string") and all(.min_selections,.max_selections; type=="number" and floor==. and .>=1 and .<=12)
 and (.options|type=="array" and length>=2 and length<=12 and all(.[]; type=="object" and keys==["id","label"] and strings_for(["id","label"])))))) and strings_for(["type","project","title","body","recipient"]) and ((has("task")|not) or (.task|type)=="string") and ((has("reply_to")|not) or (.reply_to|type)=="string") and ((has("reuse_workspace_job")|not) or (.reuse_workspace_job|type)=="string") and ((has("effort")|not) or (.effort|type)=="string") and ((has("provider")|not) or (.provider|type)=="string") and ((has("model")|not) or (.model|type)=="string") and ((has("category")|not) or (.category|type)=="string") and ((has("model_reason")|not) or (.model_reason|type)=="string") and ((has("depends_on")|not) or ((.depends_on|type)=="array" and all(.depends_on[]; type=="string" and length>0))) and ((has("reference_ids")|not) or ((.reference_ids|type)=="array" and all(.reference_ids[]; type=="string")))) and
     all(.attachments[]; exact(["path","name","media_type"]) and strings_for(["path","name","media_type"])))
 then (["text",(.text|@base64)]|@tsv),
      ((.actions // [])[] | ["action",(.type|@base64),(.project|@base64),(.title|@base64),(.body|@base64),(.recipient|@base64),((.task // "")|@base64),((.reply_to // "")|@base64),(((.depends_on // [])|map(@base64)|join(","))|@base64),((.model // "")|@base64),((.category // "")|@base64),((.model_reason // "")|@base64),((.provider // "")|@base64),((.effort // "")|@base64),((.reuse_workspace_job // "")|@base64),(((.reference_ids // [])|map(@base64)|join(","))|@base64),((.external_issue_source // "")|@base64),((.external_issue_id // "")|@base64),((.external_issue_role // "")|@base64),((.plan_key // "")|@base64),((.plan_blocked_reason // "")|@base64),((if has("clean_workspace") then (.clean_workspace|tostring) else "" end)|@base64),((.replan_from_task // "")|@base64),((.plan_predecessor // "")|@base64),((if has("technical_hold") then (.technical_hold|tostring) else "" end)|@base64),((.plan_decision_evidence // "")|@base64),((.saved_snapshot_id // "")|@base64),((.saved_snapshot_revision // "")|@base64),((.saved_snapshot_evidence // "")|@base64),((.saved_snapshot_identity // "")|@base64),((.saved_snapshot_criteria // "")|@base64),((.product_choice.mode // "")|@base64),((.product_choice.min_selections // ""|tostring)|@base64),((.product_choice.max_selections // ""|tostring)|@base64),((.product_choice.options // []|map((.id|@base64)+":"+(.label|@base64))|join(","))|@base64),((.independent_product_report_id // "")|@base64),((if .retained_checkout==null then "" else "set" end)|@base64),((.retained_checkout.source_job // "")|@base64),((.retained_checkout.accepted_report // "")|@base64),((.retained_checkout.worker // "")|@base64),((.retained_checkout.relative_path // "")|@base64)]|@tsv),
      (.attachments[] | ["attachment",(.path|@base64),(.name|@base64),(.media_type|@base64)]|@tsv)
 else error("invalid structured result") end`

type limitedBuffer struct {
	b   bytes.Buffer
	max int64
}

func (r *Runner) resultDigest(dir string) (string, error) {
	path := filepath.Join(dir, "result.json")
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > r.cfg.MaxOutputBytes {
		return "", errResultShape
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, r.cfg.MaxOutputBytes+1))
	if err != nil || n != info.Size() || n > r.cfg.MaxOutputBytes {
		return "", errors.New("native final result changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if int64(b.b.Len()+len(p)) > b.max {
		return 0, errors.New("extracted result exceeds bound")
	}
	return b.b.Write(p)
}

func artifactPath(workspace, requested string) (string, error) {
	if !filepath.IsAbs(requested) {
		if !filepath.IsLocal(requested) {
			return "", errors.New("relative attachment path must remain within the workspace")
		}
		requested = filepath.Join(workspace, requested)
	}
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", err
	}
	workspacePath, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	inside := func(base string) bool {
		rel, e := filepath.Rel(base, filepath.Clean(requested))
		return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
	}
	if !inside(root) && !inside(workspacePath) {
		return "", errors.New("attachment must remain within the workspace")
	}
	path, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", errors.New("attachment must remain within the workspace")
	}
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() {
		return "", errors.New("attachment must be a regular file")
	}
	return path, nil
}

// A service-owned input may be nominated redundantly by a PO or Root. It is
// not read here; the service independently pins the exact source and forwards
// its immutable attachment. Workers may return only workspace-authored files.
func exactInput(req runtimeapi.Request, path, name, mediaType string) (string, bool) {
	if req.Role != "po" && req.Role != "root" {
		return "", false
	}
	canonical := ""
	for _, message := range req.Context {
		for _, ref := range message.Attachments {
			if (ref.Path == path || (ref.SourcePath != "" && ref.SourcePath == path)) && ref.Path != "" && ref.Name == name && ref.MediaType == mediaType {
				if canonical != "" && canonical != ref.Path {
					return "", false
				}
				canonical = ref.Path
			}
		}
	}
	return canonical, canonical != ""
}

// For an explicit PO approval only, the exact managed path and MIME identify
// the input; its display name is descriptive and comes from the stored record.
// The service independently revalidates direct-child provenance at commit.
func approvalInput(req runtimeapi.Request, path, mediaType string) (runtimeapi.Attachment, bool) {
	if req.Role != "po" {
		return runtimeapi.Attachment{}, false
	}
	var found runtimeapi.Attachment
	for _, message := range req.Context {
		for _, ref := range message.Attachments {
			if ref.Path == path && ref.ID != "" && ref.MediaType != "" && ref.MediaType == mediaType {
				candidate := runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType}
				if found.Path != "" && found != candidate {
					return runtimeapi.Attachment{}, false
				}
				found = candidate
			}
		}
	}
	return found, found.Path != ""
}

func declaredSourceAlias(req runtimeapi.Request, path string) bool {
	for _, message := range req.Context {
		for _, ref := range message.Attachments {
			if ref.SourcePath != "" && ref.SourcePath == path {
				return true
			}
		}
	}
	return false
}

func decodeExtractedActionList(value string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	encodedValues := strings.Split(value, ",")
	items := make([]string, len(encodedValues))
	for i, encoded := range encodedValues {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, errResultShape
		}
		items[i] = string(decoded)
	}
	return items, nil
}

func extractedAction(values []string, dependencies, references []string) runtimeapi.Action {
	return runtimeapi.Action{
		Type: values[0], Project: values[1], Title: values[2], Body: values[3], Recipient: values[4],
		Task: values[5], ReplyTo: values[6], DependsOn: dependencies,
		Model: values[8], Category: values[9], ModelReason: values[10], Provider: values[11], Effort: values[12],
		ReuseWorkspaceJob: values[13], ReferenceIDs: references, ExternalIssueSource: values[15], ExternalIssueID: values[16], ExternalIssueRole: values[17],
		PlanKey: values[18], PlanBlockedReason: values[19], CleanWorkspace: values[20] == "true",
		ReplanFromTask: values[21], PlanPredecessor: values[22], TechnicalHold: values[23] == "true", PlanDecisionEvidence: values[24], SavedSnapshotID: values[25], SavedSnapshotRevision: values[26], SavedSnapshotEvidence: values[27], SavedSnapshotIdentity: values[28], SavedSnapshotCriteria: values[29], IndependentProductReportID: values[34],
	}
}

func (r *Runner) readResult(ctx context.Context, dir string, req runtimeapi.Request) (runtimeapi.Result, error) {
	result := runtimeapi.Result{Actions: make([]runtimeapi.Action, 0), Attachments: make([]runtimeapi.Attachment, 0)}
	if req.RetainedCheckoutWork {
		if err := verifyRetainedCheckout(req); err != nil {
			return result, err
		}
	}
	file := filepath.Join(dir, "result.json")
	info, err := os.Lstat(file)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > r.cfg.MaxOutputBytes {
		return result, errors.New("native final result is not a bounded regular file")
	}
	if scopedStalledReceiptDecision(req) {
		schema, err := os.ReadFile(filepath.Join(dir, "schema.json"))
		if err != nil || string(schema) != stalledReceiptDecisionSchema(req) {
			return result, errActionContractShape
		}
		return r.readStalledReceiptDecision(ctx, req, file)
	}
	worker := "no"
	if req.Role == "worker" {
		worker = "yes"
	}
	filter := extractFilter
	selectorMode, legacyBacklogSchema := false, false
	if req.Kind == runtimeapi.BacklogPlanKind {
		if err := validateBacklogPlanInput(req); err != nil {
			return result, err
		}
		filter = extractBacklogPlan
		if len(req.BacklogPlan.References) != 0 {
			filter = strings.Replace(filter, "has_reference_offer: false", "has_reference_offer: true", 1)
		}
		schema, e := os.ReadFile(filepath.Join(dir, "schema.json"))
		if e != nil {
			return result, errResultShape
		}
		if req.BacklogPlan.PreparationOnly && string(schema) != backlogPlanSelectorSchema(req) {
			return result, errResultShape
		}
		switch string(schema) {
		case backlogPlanSelectorSchema(req):
			selectorMode = true
		case backlogPlanSchema:
		case withoutBacklogPreparation(backlogPlanSchema):
			legacyBacklogSchema = true
		case withoutBacklogPreparation(backlogPlanSelectorSchema(req)):
			legacyBacklogSchema, selectorMode = true, true
		default:
			return result, errResultShape
		}
	}
	args := []string{"-r", "-e", "--arg", "worker", worker}
	contract, scoped, err := journalActionContract(dir, req)
	if err != nil {
		return result, err
	}
	delegation, mixed, guidanceDialect, err := journalMixedDelegation(ctx, r.cfg.JQPath, dir, req)
	if err != nil {
		return result, err
	}
	reportTaskProjection, err := currentPOReportTaskProjection(ctx, r.cfg.JQPath, dir, req)
	if err != nil {
		return result, err
	}
	if scoped {
		supplemental := "no"
		if req.IsolatedOperatorIntake && len(req.LocalCandidateIssueKeys) != 0 {
			supplemental = "yes"
		}
		args = append(args, "--argjson", "contract", contract.OutputSchema(), "--arg", "supplemental", supplemental)
		filter = contractResultFilter + extractFilter + ")"
	} else if mixed && delegation.Action() == "queue_work_item" {
		// The strict flat object still carries project for sibling actions.
		// Only this action can omit it because the authenticated task pins it.
		filter = `if (.actions | type) == "array" then
			.actions |= map(if .type == "queue_work_item" and (has("project") | not) then .project = "" else . end)
		else . end | ` + extractFilter
	}
	if req.StandingGuidanceSource != "" {
		if !mixed || delegation.Action() != "delegate" {
			return result, errActionContractShape
		}
		shape := priorProjectStandingGuidanceExtraction
		if req.StandingGuidanceProjectIDs != nil {
			shape = standingGuidanceExtraction
		}
		switch guidanceDialect {
		case legacyStandingGuidance:
			shape = legacyStandingGuidanceExtraction
		case earlierStandingGuidance:
			shape = earlierStandingGuidanceExtraction
		}
		if rootExistingTaskGuidanceAllowed(req) && guidanceDialect == currentStandingGuidance {
			shape = strings.ReplaceAll(shape, `.type == "delegate" or .type == "create_project"`, `.type == "delegate" or .type == "create_project" or .type == "fast_delegate"`)
		}
		filter = shape + extractFilter + `) else error("invalid standing guidance shape") end`
		if ordinaryDisposition(req) {
			filter = ordinaryDispositionExtraction + filter
		}
	}
	if receiptRevisionOffered(req) {
		args = append(args, "--arg", "receipt_revision_project", req.ProjectID)
		filter = receiptRevisionExtraction + filter
	}
	cmd := exec.CommandContext(ctx, r.cfg.JQPath, append(args, filter, file)...)
	output := &limitedBuffer{max: r.cfg.MaxOutputBytes*4 + 1024}
	cmd.Stdout = output
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && (exit.ExitCode() == 4 || exit.ExitCode() == 5) {
			if scoped {
				return result, errActionContractShape
			}
			return result, errResultShape
		}
		return result, errValidationUnavailable
	}
	rows := strings.Split(strings.TrimSuffix(output.b.String(), "\n"), "\n")
	strayTracker := false
	standingSelections := make(map[int]runtimeapi.StandingGuidanceSelection)
	omittedStandingSelections := make(map[int]bool)
	projectMismatch := false
	workerUnoffered := false
	for _, row := range rows {
		row = strings.TrimSuffix(row, "\r")
		fields := strings.Split(row, "\t")
		if len(fields) == 0 {
			return result, errors.New("empty result row")
		}
		values := make([]string, len(fields)-1)
		for i, field := range fields[1:] {
			decoded, e := base64.StdEncoding.DecodeString(field)
			if e != nil {
				return result, errors.New("invalid extracted result encoding")
			}
			values[i] = string(decoded)
		}
		switch fields[0] {
		case "standing-guidance-omitted":
			if len(values) != 1 || req.StandingGuidanceSource == "" || (guidanceDialect != currentStandingGuidance || req.StandingGuidanceProjectIDs == nil) {
				return result, errActionContractShape
			}
			index, err := strconv.Atoi(values[0])
			if err != nil || index < 0 {
				return result, errActionContractShape
			}
			omittedStandingSelections[index] = true
		case "standing-guidance":
			if len(values) != 4 || req.StandingGuidanceSource == "" {
				return result, errActionContractShape
			}
			index, err := strconv.Atoi(values[0])
			if err != nil || index < 0 {
				return result, errActionContractShape
			}
			texts, err := decodeExtractedActionList(values[1])
			if err != nil {
				return result, errActionContractShape
			}
			supersedes, err := decodeExtractedActionList(values[2])
			if err != nil {
				return result, errActionContractShape
			}
			selection := runtimeapi.StandingGuidanceSelection{Texts: texts, Supersedes: supersedes, ProjectWide: values[3] == "true"}
			if !validStandingGuidance(req, selection) {
				if guidanceDialect != currentStandingGuidance || req.StandingGuidanceProjectIDs == nil {
					return result, errActionContractBinding
				}
				omittedStandingSelections[index] = true
				continue
			}
			standingSelections[index] = selection
		case "contract_worker_unoffered":
			if !scoped || len(values) != 0 {
				return runtimeapi.Result{}, errActionContractShape
			}
			workerUnoffered = true
		case "text":
			if len(values) != 1 {
				return result, errors.New("malformed text")
			}
			result.Text = values[0]
		case "backlog-plan":
			action, err := decodeBacklogPlanAction(values)
			if err != nil {
				return result, err
			}
			if legacyBacklogSchema && action.Type == runtimeapi.BacklogPlanPreparationAction {
				return result, errRoleAction
			}

			if selectorMode && action.Recipient != "" {
				id, ok := backlogWorkerID(req, action.Recipient)
				if !ok {
					return result, errRoleAction
				}
				action.Recipient = id
			}
			result.Actions = append(result.Actions, action)
		case "action":
			if scoped {
				action, mismatch, err := decodeContractAction(values, contract, req)
				if err != nil {
					return runtimeapi.Result{}, err
				}
				projectMismatch = projectMismatch || mismatch
				result.Actions = append(result.Actions, action)
				continue
			}
			if req.POApprovalDenialAck {
				return result, errRoleAction
			}
			if req.IndependentParentOutcome && (req.Role != "po" || req.Kind != "po_followup" || req.ProjectID == "" || req.TaskID == "" || len(values) == 0 || !isolatedPlanningAction(values[0])) {
				return result, errRoleAction
			}
			if req.Kind == "root_coordination" && (req.Role != "root" || len(values) == 0 || values[0] != "answer_po_decision") {
				return result, errRoleAction
			}
			if req.Kind == "po_coordination" && (req.Role != "po" || len(values) == 0 || values[0] != "queue_work_item") {
				return result, errRoleAction
			}
			if req.Kind == "project_report_recovery" || req.Kind == runtimeapi.ProjectReportDecisionAssessmentKind || (req.Kind == "po_hold_investigation" && !technicalHoldResolutionAllowed(req)) || req.Kind == "po_uncertain_evidence" {
				return result, errRoleAction
			}
			if len(values) != 40 {
				return result, errors.New("malformed action")
			}
			if reportTaskProjection && (values[0] == "report_progress" || values[0] == "report") && values[5] != "" {
				if values[5] != req.TaskID {
					return runtimeapi.Result{}, errRoleAction
				}
				values[5] = ""
			}
			var retainedCheckout *runtimeapi.RetainedCheckoutScope
			if values[35] != "" {
				retainedCheckout = &runtimeapi.RetainedCheckoutScope{SourceJob: values[36], AcceptedReport: values[37], Worker: values[38], RelativePath: values[39]}
				if !req.RetainedCheckoutApproval || values[0] != "request_approval" || values[1] != req.ProjectID || validateRetainedScope(*retainedCheckout) != nil {
					return result, errRoleAction
				}
			}
			if (rootReportPublication(req) || runtimeapi.IsAcceptedReportFeedback(req.Kind)) && !schemaActionOffered(req, values[0]) {
				return result, errRoleAction
			}
			if values[34] != "" && (values[0] != "queue_work_item" || !initialProjectPlanAllowed(req) || !runtimeapi.ProductQuestionAllowed(req)) {
				return result, errRoleAction
			}
			choice, err := extractedProductChoice(values)
			if err != nil || (choice != nil && values[0] != runtimeapi.ProductQuestionAction && values[0] != runtimeapi.RequestProductChoiceAction) ||
				(values[0] == runtimeapi.RequestProductChoiceAction && (choice == nil || !schemaActionOffered(req, values[0]))) {
				return result, errRoleAction
			}
			if values[0] == runtimeapi.TransferSnapshotWorkAction {
				// The flat provider schema requires these fields on every action.
				// A transfer only changes ownership of the exact existing child.
				values[2], values[3], values[6] = "", "", ""
				if workerRoutingOffered(req) {
					values[8], values[11], values[12] = "", "", ""
				}
			}
			if req.Kind == runtimeapi.SnapshotStaffingKind {
				action := extractedAction(values, nil, nil)
				if req.Role != "po" || action.Project != req.ProjectID || values[7] != "" || values[14] != "" || !runtimeapi.SnapshotStaffingActionShape(action) {
					return result, errRoleAction
				}
				result.Actions = append(result.Actions, action)
				continue
			}
			if values[0] == runtimeapi.FulfillSnapshotScopeAction {
				reports, err := decodeExtractedActionList(values[7])
				if err != nil {
					return result, err
				}
				action := extractedAction(values, reports, nil)
				if values[14] != "" || !runtimeapi.SnapshotFulfillmentAllowed(req) || values[1] != req.ProjectID || !runtimeapi.SnapshotFulfillmentShape(action) {
					return result, errRoleAction
				}
				result.Actions = append(result.Actions, action)
				continue
			}
			if values[25] != "" || values[26] != "" || values[27] != "" || values[28] != "" || values[29] != "" {
				if values[25] == "" || values[26] == "" || len(values[28]) != 64 || values[29] != "" || !runtimeapi.SnapshotEvidenceKind(values[27]) || values[0] != "queue_work_item" || !initialProjectPlanAllowed(req) || req.IsolatedDirectAssignment || req.IndependentParentOutcome {
					return result, errRoleAction
				}
			}
			if values[0] == runtimeapi.PlanDecisionAction {
				if !schemaActionOffered(req, values[0]) {
					return result, errRoleAction
				}
				refs, err := decodeExtractedActionList(values[14])
				if err != nil {
					return result, err
				}
				deps, err := decodeExtractedActionList(values[7])
				if err != nil {
					return result, err
				}
				result.Actions = append(result.Actions, extractedAction(values, deps, refs))
				continue
			}
			// This field only affects decision intents. Keep valid sibling actions
			// independent if a native result fills the shared schema field.
			values[24] = ""
			if req.PlanRetirementOnly && (!planRetirementAllowed(req) || !planRetirementOnlyAction(values[0])) {
				return result, errRoleAction
			}
			if values[0] == "retire_plan_row" {
				action := extractedAction(values, nil, nil)
				if values[7] != "" || values[14] != "" || !planRetirementActionAllowed(req, action) {
					return result, errRoleAction
				}
				result.Actions = append(result.Actions, action)
				continue
			}
			if values[23] != "" && !technicalHoldSelectionAllowed(req) {
				return result, errRoleAction
			}
			if values[23] != "" && strayMetadataIgnored(req, values[0], "technical_hold") {
				values[23] = "false"
			}
			if technicalHoldResolutionAllowed(req) && (values[0] != "resolve_hold" || values[1] != req.ProjectID || values[5] != req.TaskID || strings.TrimSpace(values[3]) == "" || values[2] != "" || values[4] != "" || values[6] != "" || values[7] != "") {
				return result, errRoleAction
			}
			// Replan bindings exist only on the ordinary Root delegate and the
			// ordinary PO planned queue_work_item. Retirement references were
			// checked separately above and cannot serve as replan grants.
			if values[21] != "" && (!replanFromTaskAllowed(req) || values[0] != "delegate") {
				return result, errRoleAction
			}
			if values[22] != "" && (!planPredecessorAllowed(req) || values[0] != "queue_work_item") {
				return result, errRoleAction
			}
			if req.IsolatedDirectAssignment && (req.Role != "po" || req.Kind != "assignment" || req.ProjectID == "" || req.TaskID == "" || !isolatedPlanningAction(values[0])) {
				return result, errRoleAction
			}
			if req.IndependentParentOutcome || req.IsolatedDirectAssignment {
				// This mode has a service-side transaction for each allowed row.
				// Preserve its typed fields so invalid optional proposals can be
				// rejected there without dropping sibling work or progress.
				dependencies, err := decodeExtractedActionList(values[7])
				if err != nil {
					return result, err
				}
				references, err := decodeExtractedActionList(values[14])
				if err != nil {
					return result, err
				}
				result.Actions = append(result.Actions, extractedAction(values, dependencies, references))
				continue
			}
			if req.Kind == "po_coordination" && (values[7] != "" || values[13] != "") {
				return result, errRoleAction
			}
			if req.FastHandoff && values[0] != "queue_work_item" {
				return result, errRoleAction
			}
			if req.Kind == runtimeapi.LocalHoldDecisionReviewKind && (values[0] != "request_approval" || values[5] != "" || values[7] != "") {
				return result, errRoleAction
			}
			if !directRootParentActionAllowed(req, values[0]) {
				return result, errRoleAction
			}
			if !actionAllowed(req.Role, values[0]) && !(technicalHoldResolutionAllowed(req) && values[0] == "resolve_hold") {
				if req.Role == "worker" {
					return result, errWorkerAction
				}
				return result, errRoleAction
			}
			if values[0] == runtimeapi.RecordStandingGuidanceAction {
				if _, selected := standingSelections[len(result.Actions)]; !selected {
					return result, errActionContractBinding
				}
			}
			if req.StandingGuidanceProjectIDs != nil && guidanceDialect == currentStandingGuidance {
				if (values[0] == runtimeapi.RecordStandingGuidanceAction && !slices.Contains(*req.StandingGuidanceProjectIDs, values[1])) ||
					(len(*req.StandingGuidanceProjectIDs) == 0 && values[0] == "delegate") {
					return result, errActionContractBinding
				}
				if len(*req.StandingGuidanceProjectIDs) == 0 && (values[0] == "delegate_decision" ||
					values[0] == "fast_delegate" && !rootExistingTaskOffered(req)) {
					return result, errActionContractBinding
				}
			}
			if (values[0] == runtimeapi.ForwardWorkerQuestionAction || values[0] == runtimeapi.RelayWorkerAnswerAction) && !schemaActionOffered(req, values[0]) {
				return result, errRoleAction
			}
			if req.BlockedParentReceiptReview && !schemaActionOffered(req, values[0]) {
				return result, errRoleAction
			}
			if req.IndependentReviewIsolation && req.Kind == "review" && values[0] != "accept_result" && values[0] != "report" && values[0] != "report_progress" && values[0] != "hold_task" && values[0] != "request_approval" && values[0] != runtimeapi.RequestReceiptEvidenceAction && values[0] != runtimeapi.RequestReceiptRevisionAction {
				return result, errRoleAction
			}
			if len(req.ReviewBatch) > 0 {
				matched := false
				for _, item := range req.ReviewBatch {
					if values[5] == item.TaskID {
						matched = true
					}
				}
				if !matched || (values[0] != "accept_result" && values[0] != "report" && values[0] != "hold_task" && values[0] != "request_approval") || values[1] != req.ProjectID {
					return result, errRoleAction
				}
			}
			if values[0] == "propose_work" && (!req.POIntake || req.Role != "po" || (req.Kind != "operator_message" && req.Kind != "project_message") || req.TaskID != "" || values[1] != req.ProjectID || strings.TrimSpace(values[2]) == "" || strings.TrimSpace(values[3]) == "" || values[4] != "" || values[5] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if req.POIntake && values[0] != "propose_work" {
				return result, errRoleAction
			}
			if values[5] != "" && values[0] != runtimeapi.ProjectApprovalAssessmentAction && values[0] != runtimeapi.TransferSnapshotWorkAction && values[0] != "resolve_hold" && values[0] != "investigate_hold" && values[0] != "fast_delegate" && values[0] != "answer_po_decision" && !(len(req.ReviewBatch) > 0 && (values[0] == "accept_result" || values[0] == "report" || values[0] == "hold_task" || values[0] == "request_approval")) {
				return result, errRoleAction
			}
			if values[0] == "request_root_decision" && (!coordinationRequestAllowed(req) || values[1] != req.ProjectID || strings.TrimSpace(values[2]) == "" || strings.TrimSpace(values[3]) == "" || len(values[3]) > 65536 || strings.TrimSpace(values[4]) == "" || values[5] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if values[0] == "answer_po_decision" && (req.Role != "root" || req.Kind != "root_coordination" || req.ProjectID == "" || req.TaskID == "" || values[1] != req.ProjectID || values[5] != req.TaskID || values[2] != "" || (values[3] != "fresh_allocation" && values[3] != "defer") || values[4] != "" || values[6] != "") {
				return result, errRoleAction
			}
			localDecision := (req.LocalHoldSupervisor || req.Kind == runtimeapi.LocalHoldDecisionReviewKind) && values[0] == "request_approval"
			if localDecision && (!localHoldDecisionOffered(req) || values[1] != req.ProjectID || !slices.Contains(req.LocalHoldDecisionRefs, values[6]) ||
				strings.TrimSpace(values[2]) == "" || len(values[2]) > 250 || strings.TrimSpace(values[3]) == "" || len(values[3]) > 4096 ||
				(values[4] != "" && values[4] != "operator")) {
				return result, errRoleAction
			}
			if values[6] != "" && values[0] != runtimeapi.ForwardWorkerQuestionAction && values[0] != runtimeapi.RelayWorkerAnswerAction && values[0] != "post_group" && values[0] != "request_artifact" && values[0] != runtimeapi.RequestReceiptEvidenceAction && values[0] != runtimeapi.ProductQuestionAction && !localDecision {
				if req.Role != "root" || values[0] != "delegate" {
					return result, errRoleAction
				}
			}
			if req.LocalHoldSupervisor && values[0] != "delegate" && values[0] != "investigate_hold" && !localDecision {
				return result, errRoleAction
			}
			if req.LocalHoldSupervisor && values[0] == "delegate" && (values[1] != req.ProjectID || strings.TrimSpace(values[2]) == "" || strings.TrimSpace(values[3]) == "" || values[4] != "" || values[5] != "") {
				return result, errRoleAction
			}
			if values[0] == "investigate_hold" && (!req.LocalHoldSupervisor || req.Role != "root" || req.Kind != "task_blocked" || values[1] != req.ProjectID || values[5] != req.TaskID || values[2] != "" || strings.TrimSpace(values[3]) == "" || len(values[3]) > 4096 || values[4] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if (req.Kind == "root_backlog" || req.Kind == "root_independent_backlog") && (req.Role != "root" || values[0] != "delegate" || values[1] != req.ProjectID || strings.TrimSpace(values[2]) == "" || strings.TrimSpace(values[3]) == "" || values[5] != "") {
				return result, errRoleAction
			}
			if values[0] == "handoff_evidence" && (req.Role != "root" || req.Kind != "operator_message" || strings.TrimSpace(values[1]) == "" || values[2] != "" || strings.TrimSpace(values[3]) == "" || values[4] != "" || values[5] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if req.RootExistingTask != nil && values[0] == "fast_delegate" &&
				(values[1] != req.RootExistingTask.ProjectID || values[5] != req.RootExistingTask.TaskID) {
				return result, errActionContractBinding
			}
			if values[0] == "fast_delegate" && (!req.FastRouting || req.Role != "root" || req.Kind != "operator_message" || strings.TrimSpace(values[1]) == "" || values[2] != "" || strings.TrimSpace(values[3]) == "" || values[4] != "" || strings.TrimSpace(values[5]) == "" || values[6] != "") {
				return result, errRoleAction
			}
			if values[0] == "send_operator_previews" && (req.Kind != "work" || !req.OperatorPreviews || values[1] != "" || values[2] != "" || values[3] != "" || values[4] != "" || values[5] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if values[0] == "share_with_po" && values[18] != "" && !slices.ContainsFunc(req.SupplementalEvidenceOffers, func(o runtimeapi.SupplementalEvidenceOffer) bool { return o.Key == values[18] }) {
				return result, errRoleAction
			}

			if values[0] == "share_with_po" && (req.Role != "worker" || req.Kind != "operator_message" || values[1] != "" || values[2] != "" || strings.TrimSpace(values[3]) == "" || len(values[3]) > 4096 || values[4] != "" || values[5] != "" || values[6] != "") {
				return result, errRoleAction
			}
			if values[0] == "report_progress" && (req.TaskID == "" || req.Kind == "operator_message" || req.Kind == "project_message" || (values[1] != "" && values[1] != req.ProjectID) || values[2] != "" || strings.TrimSpace(values[3]) == "" || (values[4] != "" && values[4] != "root")) {
				return result, errRoleAction
			}
			if values[0] == "hold_task" && ((values[1] != "" && values[1] != req.ProjectID) || strings.TrimSpace(values[3]) == "" || (values[4] != "" && values[4] != "root")) {
				return result, errRoleAction
			}
			if values[0] == "resolve_hold" && req.Kind == "task_blocked" && (req.TaskID == "" || values[5] != req.TaskID || values[1] != req.ProjectID || values[2] != "" || strings.TrimSpace(values[3]) == "" || values[4] != "") {
				return result, errRoleAction
			}
			if values[0] == "request_artifact" && artifactRecoveryAllowed(req) {
				for _, column := range artifactRequestIgnoredColumns {
					values[column] = ""
				}
			}
			for column, field := range flatMetadataColumns {
				if values[column] != "" && strayMetadataIgnored(req, values[0], field) {
					strayTracker = strayTracker || column >= 15
					values[column] = ""
				}
			}
			var dependencies []string
			if values[7] != "" {
				scopedDecision := values[0] == "request_approval" && runtimeapi.ScopedProjectDecisionAllowed(req)
				if values[0] != "queue_work_item" && !scopedDecision {
					return result, errRoleAction
				}
				for _, encoded := range strings.Split(values[7], ",") {
					decoded, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil {
						return result, errResultShape
					}
					if scopedDecision && (!slices.Contains(req.ProjectApprovalSubjects, string(decoded)) || slices.Contains(dependencies, string(decoded))) {
						return result, errRoleAction
					}
					dependencies = append(dependencies, string(decoded))
				}
			}
			if (values[8] != "" || values[11] != "" || values[12] != "") && !workerRoutingAccepted(req, values[0]) {
				return result, errRoleAction
			}
			if (values[9] != "" || values[10] != "") && (req.Role != "po" || values[0] != "queue_work_item") {
				return result, errRoleAction
			}
			if values[13] != "" && (req.Role != "po" || (values[0] != "queue_work_item" && values[0] != "request_root_decision")) {
				return result, errRoleAction
			}
			var referenceIDs []string
			if values[14] != "" {
				if req.Kind != runtimeapi.AcceptedReportFeedbackKind && values[0] != runtimeapi.RequestReceiptEvidenceAction && !(req.RootFileHandoffProject != "" && req.Role == "root" && req.Kind == "operator_message" && values[0] == "handoff_evidence" && values[1] == req.RootFileHandoffProject) &&
					(!referenceSelectionAllowed(req) || (values[0] != "queue_work_item" && values[0] != runtimeapi.ProductQuestionAction)) {
					return result, errRoleAction
				}
				seen := map[string]bool{}
				for _, encoded := range strings.Split(values[14], ",") {
					decoded, err := base64.StdEncoding.DecodeString(encoded)
					id := string(decoded)
					if err != nil || !referenceIDPattern.MatchString(id) || seen[id] || len(referenceIDs) >= 32 {
						return result, errResultShape
					}
					seen[id] = true
					referenceIDs = append(referenceIDs, id)
				}
			}
			if (values[15] != "" || values[16] != "" || values[17] != "" || (values[18] != "" && values[0] != "share_with_po") || values[19] != "") && (!initialProjectPlanAllowed(req) || (values[0] != "queue_work_item" && values[0] != "request_artifact")) {
				return result, errRoleAction
			}
			// An oversized title is a row-scoped planning rejection in the
			// service, as for queue_work_item.
			if values[0] == "request_artifact" && (!artifactRecoveryAllowed(req) || values[1] != req.ProjectID || strings.TrimSpace(values[3]) == "" || values[4] != "" || values[5] != "" || values[6] == "" || values[14] != "" || values[18] == "") {
				return result, errRoleAction
			}
			if (values[15] != "" || values[16] != "" || values[17] != "") && (values[15] == "" || values[16] == "" || values[17] == "") {
				return result, errResultShape
			}
			if values[20] != "" && (!cleanWorkspaceSelectionAllowed(req) || (values[0] != "queue_work_item" && values[20] != "false") || (values[20] == "true" && values[13] != "")) {
				return result, errRoleAction
			}
			action := extractedAction(values, dependencies, referenceIDs)
			action.ProductChoice = choice
			action.RetainedCheckout = retainedCheckout
			if action.Type == runtimeapi.RequestReceiptRevisionAction && (!receiptRevisionOffered(req) ||
				!runtimeapi.ReceiptRevisionActionValid(action, req.ProjectID)) {
				return result, errRoleAction
			}
			if action.Type == runtimeapi.RequestReceiptEvidenceAction && (!schemaActionOffered(req, action.Type) ||
				!runtimeapi.ReceiptEvidenceActionValid(action, req.ProjectID) || !slices.Contains(req.ReceiptEvidenceFiles, action.ReferenceIDs[0])) {
				return result, errRoleAction
			}

			if action.Type == runtimeapi.RequestProductChoiceAction {
				if req.Kind == runtimeapi.AcceptedReportFeedbackKind {
					if !runtimeapi.AcceptedReportFeedbackChoiceShape(action) || action.Project != req.ProjectID {
						return result, errRoleAction
					}
				} else if rootReportPublication(req) {
					if !runtimeapi.ProjectReportChoiceShape(action, req.ProjectID) {
						return result, errRoleAction
					}
				} else if !runtimeapi.RootProductChoiceShape(action) {
					return result, errRoleAction
				}
			}
			if action.Type == runtimeapi.ProductQuestionAction &&
				(!runtimeapi.ProductQuestionAllowed(req) || action.Project != req.ProjectID || !runtimeapi.ProductQuestionShape(action)) {
				return result, errRoleAction
			}
			if req.ProjectApprovalAnswer || action.Type == runtimeapi.ProjectApprovalAssessmentAction {
				if !runtimeapi.ProjectApprovalAssessmentAllowed(req) || action.Project != req.ProjectID || !runtimeapi.ProjectApprovalAssessmentShape(action) {
					return result, errRoleAction
				}
			}
			if action.Type == runtimeapi.TransferSnapshotWorkAction &&
				(!runtimeapi.SnapshotTransferAllowed(req) || action.Project != req.ProjectID || !runtimeapi.SnapshotTransferActionShape(action)) {
				return result, errRoleAction
			}
			if mixed {
				normalized, ok := delegation.Normalize(action)
				if !ok {
					return runtimeapi.Result{}, errActionContractBinding
				}
				action = normalized
			}
			result.Actions = append(result.Actions, action)
		case "attachment":
			if rootReportPublication(req) || req.Kind == runtimeapi.ProjectReportDecisionAssessmentKind || req.ProjectApprovalAnswer || req.Kind == "root_coordination" || req.Kind == "po_coordination" || req.IndependentParentOutcome || req.IsolatedDirectAssignment || req.PlanRetirementOnly {
				return result, errRoleAction
			}
			if len(req.ReviewBatch) > 0 {
				return result, errRoleAction
			}
			if req.Kind == "po_hold_investigation" || req.Kind == "po_uncertain_evidence" {
				return result, errRoleAction
			}
			if len(values) != 3 {
				return result, errors.New("malformed attachment")
			}
			if len(result.Actions) == 1 && result.Actions[0].Type == "request_approval" {
				if canonical, ok := approvalInput(req, values[0], values[2]); ok {
					result.Attachments = append(result.Attachments, canonical)
					continue
				}
			}
			if canonical, ok := exactInput(req, values[0], values[1], values[2]); ok {
				result.Attachments = append(result.Attachments, runtimeapi.Attachment{Path: canonical, Name: values[1], MediaType: values[2]})
				continue
			}
			if declaredSourceAlias(req, values[0]) {
				return result, errResultAttachment
			}
			path, e := artifactPath(req.Workspace, values[0])
			if e != nil {
				return result, errResultAttachment
			}
			result.Attachments = append(result.Attachments, runtimeapi.Attachment{Path: path, Name: values[1], MediaType: values[2]})
		default:
			return result, errors.New("unknown structured result row")
		}
	}
	if recoveredStalledReceiptReview(req) && !recoveredStalledReceiptResultAllowed(req, result) {
		return runtimeapi.Result{}, errRoleAction
	}
	if scoped {
		if !contract.ValidateResult(result) {
			return runtimeapi.Result{}, errActionContractBinding
		}
		if projectMismatch && workerUnoffered {
			return runtimeapi.Result{}, errActionContractBinding
		}
		if projectMismatch {
			return runtimeapi.Result{}, errActionContractProject
		}
		if workerUnoffered {
			return runtimeapi.Result{}, errActionContractWorker
		}
		return result, nil
	}
	for index, selection := range standingSelections {
		if index >= len(result.Actions) || strings.TrimSpace(result.Actions[index].Project) == "" {
			return result, errActionContractBinding
		}
		action := &result.Actions[index]
		if action.Type == runtimeapi.RecordStandingGuidanceAction {
			if len(result.Actions) != 1 || len(result.Attachments) != 0 {
				return result, errActionContractBinding
			}
		} else if action.Type != "delegate" && action.Type != "create_project" && !(action.Type == "fast_delegate" && rootExistingTaskGuidanceAllowed(req)) {
			return result, errActionContractBinding
		} else if (action.Type == "delegate" && req.StandingGuidanceProjectIDs != nil &&
			!slices.Contains(*req.StandingGuidanceProjectIDs, action.Project)) || action.ReplanFromTask != "" || len(result.Attachments) != 0 ||
			(action.Type == "create_project" && (!selection.ProjectWide || len(selection.Supersedes) != 0)) {
			if guidanceDialect != currentStandingGuidance || req.StandingGuidanceProjectIDs == nil {
				return result, errActionContractBinding
			}
			omittedStandingSelections[index] = true
			continue
		}
		action.StandingGuidance = &selection
	}
	for index := range omittedStandingSelections {
		if index >= len(result.Actions) || strings.TrimSpace(result.Actions[index].Project) == "" ||
			(result.Actions[index].Type != "delegate" && result.Actions[index].Type != "create_project" &&
				!(result.Actions[index].Type == "fast_delegate" && rootExistingTaskGuidanceAllowed(req))) {
			return result, errActionContractBinding
		}
	}
	if rootExistingTaskOffered(req) {
		offer := req.RootExistingTask
		for _, action := range result.Actions {
			if action.Type == "fast_delegate" && (len(result.Actions) != 1 || len(result.Attachments) != 0) ||
				offer.Confirmed && action.Type != "fast_delegate" {
				return runtimeapi.Result{}, errRoleAction
			}
		}
		if offer.Confirmed && (len(result.Attachments) != 0 || len(result.Actions) == 0 && strings.TrimSpace(result.Text) == "") {
			return runtimeapi.Result{}, errRoleAction
		}
	}
	if len(omittedStandingSelections) != 0 {
		result.Text = standingGuidanceOmittedReceipt
	}
	if (req.LocalCandidateWork || req.StandingSource != nil || req.RetainedCheckoutWork) && len(result.Actions) != 0 {
		return result, errRoleAction
	}
	if slices.ContainsFunc(result.Actions, func(a runtimeapi.Action) bool { return a.RetainedCheckout != nil }) {
		if len(result.Actions) != 2 || result.Actions[0].Type != "report" || result.Actions[1].RetainedCheckout == nil {
			return result, errRoleAction
		}
	}
	if req.LocalCandidateIntake && !validLocalCandidateIntakeResult(req, result) {
		return result, errRoleAction
	}
	// Tracker fields also select the durable plan path for the whole result.
	// Clear a stray copy only when a work row already makes the result a plan,
	// so the cleared result takes the same path; a sole stray copy still fails.
	if strayTracker && !slices.ContainsFunc(result.Actions, func(a runtimeapi.Action) bool {
		return a.Type == "queue_work_item" && (a.PlanKey != "" || a.PlanBlockedReason != "" || a.ExternalIssueSource != "" || a.ExternalIssueID != "" || a.ExternalIssueRole != "" || a.PlanPredecessor != "")
	}) {
		return result, errRoleAction
	}
	if (technicalHoldResolutionAllowed(req) || req.POIntake || req.FastHandoff || req.LocalHoldSupervisor || (req.Kind == "root_backlog" || req.Kind == "root_independent_backlog") || req.Kind == "root_coordination" || req.Kind == "po_coordination" || (req.Role == "worker" && req.Kind == "operator_message")) && len(result.Actions) > 1 {
		return result, errRoleAction
	}
	if ((req.Kind == "root_backlog" || req.Kind == "root_independent_backlog") || req.FastHandoff || (req.POIntake && len(result.Actions) != 0)) && len(result.Attachments) != 0 {
		return result, errRoleAction
	}
	if req.LocalHoldSupervisor && len(result.Actions) == 1 && result.Actions[0].Type == "request_approval" {
		if len(result.Attachments) != 0 {
			return result, errRoleAction
		}
		result.Text = ""
	}
	if runtimeapi.IsPlanRowDecisionJob(req.Kind) && !runtimeapi.ValidPlanRowDecisionResult(req, result) {
		return result, errRoleAction
	}
	if req.Kind == runtimeapi.LocalHoldDecisionReviewKind && (len(result.Actions) > 1 || len(result.Attachments) != 0 || strings.TrimSpace(result.Text) != "") {
		return result, errRoleAction
	}
	if (req.Kind == runtimeapi.LocalHoldAnswerAssessmentKind || req.Kind == runtimeapi.RootProductChoiceAnswerKind) && (len(result.Actions) != 0 || len(result.Attachments) != 0 || strings.TrimSpace(result.Text) == "") {
		return result, errRoleAction
	}
	if runtimeapi.IsAcceptedReportFeedback(req.Kind) && (len(result.Actions) > 1 || len(result.Attachments) != 0 || strings.TrimSpace(result.Text) == "") {
		return result, errRoleAction
	}
	if req.IsolatedOperatorIntake {
		// In this intake the service pins one project for every offered row.
		// Accept an omitted redundant project without honoring any other ID.
		if len(req.LocalCandidateIssueKeys) != 0 {
			for i := range result.Actions {
				if result.Actions[i].Type == "queue_work_item" && result.Actions[i].Project == "" {
					result.Actions[i].Project = req.ProjectID
				}
			}
		}
		if !runtimeapi.ValidIsolatedIntakeResult(req, result) {
			return result, errRoleAction
		}
	}
	if runtimeapi.WorkerQuestionConversation(req.Kind) && (len(result.Attachments) != 0 || len(result.Actions) > 1 ||
		(len(result.Actions) == 1 && !schemaActionOffered(req, result.Actions[0].Type))) {
		return result, errRoleAction
	}
	if req.PODecisionAssignment && (len(result.Actions) > 1 || len(result.Attachments) != 0 ||
		(len(result.Actions) == 1 && !req.PODecisionActionAllowed(result.Actions[0].Type))) {
		return result, errRoleAction
	}
	for _, action := range result.Actions {
		if action.Type == "delegate_decision" && (len(result.Actions) != 1 || len(result.Attachments) != 0 ||
			strings.TrimSpace(action.Project) == "" || strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" ||
			action.Recipient != "" || action.Task != "" || action.ReplyTo != "" || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0) {
			return result, errRoleAction
		}
	}
	if req.CorrectionPreapplyReport && (len(result.Actions) != 0 || len(result.Attachments) != 0) {
		return result, errRoleAction
	}
	if req.PlanRetirementOnly && !planRetirementOnlyResult(result) {
		return result, errRoleAction
	}
	if req.Kind == runtimeapi.BacklogPlanKind {
		return result, validateBacklogPlanResult(req, result)
	}
	return result, nil
}
