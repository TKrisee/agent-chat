// Package runtimeapi is the contract between the durable service and a runtime.
package runtimeapi

import (
	"context"
	"errors"
	"runtime"
	"time"
)

// RetainedCheckoutHostSupported is true where the native runner can enforce the
// retained checkout’s workspace-only offline process boundary.
const RetainedCheckoutHostSupported = runtime.GOOS == "darwin"

type State string

// ModelCatalog lists executable model slugs available to the selected runtime.
type ModelCatalog interface {
	Models(context.Context) ([]string, error)
}

type ModelDescriptor struct {
	ID            string   `json:"id"`
	DefaultEffort string   `json:"default_effort,omitempty"`
	Efforts       []string `json:"efforts,omitempty"`
}
type DetailedModelCatalog interface {
	ModelDetails(context.Context) ([]ModelDescriptor, error)
}

type ProviderModelCatalog interface {
	ModelsForProvider(context.Context, string) ([]string, error)
}

type LocalModelCatalog interface {
	LocalModels(context.Context, int) ([]string, error)
}

const (
	NotStarted State = "not_started"
	Running    State = "running"
	Completed  State = "completed"
	Unknown    State = "unknown"
)

type Runner interface {
	Execute(context.Context, Request) (Result, error)
	Recover(context.Context, Request) (Result, State, error)
}

// DiagnosticReader is optional. It can provide a short, single-line reason
// safe for operator display when Recover returns Unknown. Implementations must
// avoid provider output, workspace contents and credentials in that reason.
type DiagnosticReader interface {
	Diagnostic(Request) (string, error)
}

const ProjectReportDecisionAssessmentKind = "project_report_decision_assessment"

const MaxPOEvidenceImages = 16

type SupplementalEvidenceOffer struct {
	Key   string `json:"key"`
	Issue string `json:"issue"`
}

type StandingSourceInput struct {
	Repository         string   `json:"repository"`
	Revision           string   `json:"revision"`
	Root               string   `json:"root"`
	ManifestSHA256     string   `json:"manifest_sha256"`
	UnavailableModules []string `json:"unavailable_modules,omitempty"`
}

type Request struct {
	StandingSource             *StandingSourceInput `json:"standing_source,omitempty"`
	StandingGuidanceSource     string               `json:"standing_guidance_source,omitempty"`
	CurrentRootRequestSource   string               `json:"current_root_request_source,omitempty"`
	StandingGuidanceProjectIDs *[]string            `json:"standing_guidance_project_ids,omitempty"`

	ReceiptEvidenceReassessment        bool                         `json:"receipt_evidence_reassessment,omitempty"`
	StalledReceiptHistory              string                       `json:"stalled_receipt_history,omitempty"`
	StalledReceiptDecision             bool                         `json:"stalled_receipt_decision,omitempty"`
	StalledReceiptRecovery             string                       `json:"stalled_receipt_recovery,omitempty"`
	ReceiptRevision                    *ReceiptRevisionOffer        `json:"receipt_revision,omitempty"`
	ReceiptEvidenceFiles               []string                     `json:"receipt_evidence_files,omitempty"`
	BacklogMilestonePublication        bool                         `json:"backlog_milestone_publication,omitempty"`
	DirectRootParentAssignment         bool                         `json:"direct_root_parent_assignment,omitempty"`
	RetainedCheckoutWork               bool                         `json:"retained_checkout_work,omitempty"`
	RetainedCheckoutIdentity           string                       `json:"retained_checkout_identity,omitempty"`
	RetainedCheckoutApproval           bool                         `json:"retained_checkout_approval,omitempty"`
	ProjectReportDecisionRecorded      bool                         `json:"project_report_decision_recorded,omitempty"`
	ProductAnswerEvidence              bool                         `json:"product_answer_evidence,omitempty"`
	IsolatedOperatorIntake             bool                         `json:"isolated_operator_intake,omitempty"`
	LocalCandidateIntake               bool                         `json:"local_candidate_intake,omitempty"`
	LocalCandidateWork                 bool                         `json:"local_candidate_work,omitempty"`
	FencedPODirectReceipt              bool                         `json:"fenced_po_direct_receipt,omitempty"`
	FencedPODirectReceiptIssues        []FencedPODirectReceiptIssue `json:"fenced_po_direct_receipt_issues,omitempty"`
	FencedPODirectReceiptTasks         []FencedPODirectReceiptTask  `json:"fenced_po_direct_receipt_tasks,omitempty"`
	FencedPOEvidence                   bool                         `json:"fenced_po_evidence,omitempty"`
	LocalCandidateSourceRoot           string                       `json:"local_candidate_source_root,omitempty"`
	LocalCandidateSourceRevision       string                       `json:"local_candidate_source_revision,omitempty"`
	PlanRowAnswerAuthorized            bool                         `json:"plan_row_answer_authorized,omitempty"`
	TechnicalHoldSelection             bool                         `json:"technical_hold_selection,omitempty"`
	AllowTechnicalHoldResolution       bool                         `json:"allow_technical_hold_resolution,omitempty"`
	CleanWorkspaceSelection            bool                         `json:"clean_workspace_selection,omitempty"`
	ArtifactRecovery                   bool                         `json:"artifact_recovery,omitempty"`
	InitialProjectPlan                 bool                         `json:"initial_project_plan,omitempty"`
	ProjectApprovalSubjects            []string                     `json:"project_approval_subjects,omitempty"`
	ProjectApprovalAnswer              bool                         `json:"project_approval_answer,omitempty"`
	ReviewBatch                        []ReviewBatchItem            `json:"review_batch,omitempty"`
	BacklogPlan                        *BacklogPlanInput            `json:"backlog_plan,omitempty"`
	POIntake                           bool                         `json:"po_intake,omitempty"`
	POCoordination                     bool                         `json:"po_coordination,omitempty"`
	ReferenceSelection                 bool                         `json:"reference_selection,omitempty"`
	RootFileHandoffProject             string                       `json:"root_file_handoff_project,omitempty"`
	Provider                           string                       `json:"provider,omitempty"`
	ProviderID                         string                       `json:"provider_id,omitempty"`
	ProviderPort                       int                          `json:"provider_port,omitempty"`
	ModelSelection                     bool                         `json:"model_selection,omitempty"`
	ID                                 string                       `json:"id"`
	AgentID                            string                       `json:"agent_id"`
	Role                               string                       `json:"role"`
	ProjectID                          string                       `json:"project_id"`
	TaskID                             string                       `json:"task_id"`
	Kind                               string                       `json:"kind,omitempty"`
	RootExistingTask                   *RootExistingTaskOffer       `json:"root_existing_task,omitempty"`
	FastRouting                        bool                         `json:"fast_routing,omitempty"`
	FastHandoff                        bool                         `json:"fast_handoff,omitempty"`
	Workspace                          string                       `json:"workspace"`
	Scratch                            string                       `json:"scratch,omitempty"`
	ReportOnly                         bool                         `json:"report_only,omitempty"`
	PODecisionAssignment               bool                         `json:"po_decision_assignment,omitempty"`
	POApprovalDenialAck                bool                         `json:"po_approval_denial_ack,omitempty"`
	CorrectionPreapplyReport           bool                         `json:"correction_preapply_report,omitempty"`
	ChildReceiptOnly                   bool                         `json:"child_receipt_only,omitempty"`
	IndependentReviewIsolation         bool                         `json:"independent_review_isolation,omitempty"`
	BlockedParentReceiptReview         bool                         `json:"blocked_parent_receipt_review,omitempty"`
	IndependentPOContinuationIsolation bool                         `json:"independent_po_continuation_isolation,omitempty"`
	IndependentParentOutcome           bool                         `json:"independent_parent_outcome,omitempty"`
	IsolatedDirectAssignment           bool                         `json:"isolated_direct_assignment,omitempty"`
	LocalCandidateReportIDs            []string                     `json:"local_candidate_report_ids,omitempty"`
	// SupplementalEvidenceOffers lists the exact deferred rows a worker may
	// cite when sharing evidence in this private turn.
	SupplementalEvidenceOffers []SupplementalEvidenceOffer `json:"supplemental_evidence_offers,omitempty"`
	// Pinned lists are supplied by the service. They may be empty when no
	// references or rows are offered. Older requests lack the marker.
	ActionOffersPinned       bool                `json:"action_offers_pinned,omitempty"`
	ActionReferenceIDs       []string            `json:"action_reference_ids,omitempty"`
	ActionPlanKeys           []string            `json:"action_plan_keys,omitempty"`
	LocalCandidateIssueKeys  []string            `json:"local_candidate_issue_keys,omitempty"`
	IsolatedReadyActions     []Action            `json:"isolated_ready_actions,omitempty"`
	ChildHoldReview          bool                `json:"child_hold_review,omitempty"`
	ParentHoldProgressReview bool                `json:"parent_hold_progress_review,omitempty"`
	ParentPlanning           bool                `json:"parent_planning,omitempty"`
	LocalHoldSupervisor      bool                `json:"local_hold_supervisor,omitempty"`
	LocalHoldDecisionRefs    []string            `json:"local_hold_decision_refs,omitempty"`
	OperatorPreviews         bool                `json:"operator_previews,omitempty"`
	AllowOperatorResolveHold bool                `json:"allow_operator_resolve_hold,omitempty"`
	ReplanPlanRows           []ReplanPlanRow     `json:"replan_plan_rows,omitempty"`
	PlanRetirementRows       []PlanRetirementRow `json:"plan_retirement_rows,omitempty"`
	PlanRetirementOnly       bool                `json:"plan_retirement_only,omitempty"`
	DeltaPlanning            bool                `json:"delta_planning,omitempty"`
	CurrentPlanRows          []CurrentPlanRow    `json:"current_plan_rows,omitempty"`
	CurrentPlanTruncated     bool                `json:"current_plan_truncated,omitempty"`
	Model                    string              `json:"model"`
	Effort                   string              `json:"effort"`
	Instructions             string              `json:"instructions"`
	Context                  []Message           `json:"context,omitempty"`
}

// ReplanPlanRow is one app-verified row of a prior blocked plan that an ordinary
// PO planning turn may cite as a predecessor. Reference is the exact
// app-issued "plan_job_id/item_key"; the row confers no authority by itself.
// CurrentPlanRow is a bounded informational snapshot, not dispatch authority.
type CurrentPlanRow struct {
	Reference           string `json:"reference"`
	Key                 string `json:"key"`
	Status              string `json:"status"`
	ChildStatus         string `json:"child_status,omitempty"`
	ExternalIssueSource string `json:"external_issue_source,omitempty"`
	ExternalIssueID     string `json:"external_issue_id,omitempty"`
	ExternalIssueRole   string `json:"external_issue_role,omitempty"`
	Reason              string `json:"reason,omitempty"`
}

type ReplanPlanRow struct {
	Reference                   string   `json:"reference"`
	Title                       string   `json:"title"`
	ExternalIssueSource         string   `json:"external_issue_source"`
	ExternalIssueID             string   `json:"external_issue_id"`
	ExternalIssueRole           string   `json:"external_issue_role"`
	ProductIndependenceReport   string   `json:"product_independence_report,omitempty"`
	ProductIndependenceQuestion string   `json:"product_independence_question,omitempty"`
	ProductIndependenceAction   string   `json:"product_independence_action,omitempty"`
	UnresolvedPredecessors      []string `json:"unresolved_predecessors,omitempty"`
}

// PlanRetirementRow identifies one prior row the app offers for explicit retirement.
// Reference encodes the exact plan job ID and zero-based ordinal.
type PlanRetirementRow struct {
	Reference string `json:"reference"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

const BacklogPlanKind = "po_backlog_plan"
const LocalHoldDecisionReviewKind = "root_hold_decision_review"
const LocalHoldAnswerAssessmentKind = "po_hold_answer_assessment"
const BacklogPlanIssueAction = "plan_backlog_issue"
const BacklogPlanPreparationAction = "plan_backlog_preparation"
const BacklogPreparationDependencyPrefix = "prep:"
const MaxBacklogPlanChunk = 24

// BacklogPlanInput contains one chunk of an authenticated app-owned snapshot.
// DependencyIssueIDs can include issues outside this chunk in the same snapshot.
type BacklogPlanInput struct {
	// A non-nil ID pins the source offer, including an explicit empty ID for no source.
	StalledSourceID    *string               `json:"stalled_source_id,omitempty"`
	PreparationOnly    bool                  `json:"preparation_only,omitempty"`
	SnapshotID         string                `json:"snapshot_id"`
	ParentTaskID       string                `json:"parent_task_id"`
	Cursor             int                   `json:"cursor"`
	Issues             []BacklogIssue        `json:"issues"`
	Workers            []BacklogWorker       `json:"workers"`
	References         []BacklogReference    `json:"references,omitempty"`
	StandingGuidance   string                `json:"standing_guidance,omitempty"`
	DependencyIssueIDs []string              `json:"dependency_issue_ids,omitempty"`
	ExistingTasks      []BacklogExistingTask `json:"existing_tasks,omitempty"`
}

type BacklogIssue struct {
	ID          string `json:"id"`
	Revision    string `json:"revision"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	StateType   string `json:"state_type"`
	Description string `json:"description"`
}

const MaxBacklogReferences = 32

// BacklogReference describes a selectable original without exposing its contents.
type BacklogReference struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

type BacklogWorker struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type BacklogExistingTask struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Status          string `json:"status"`
	Held            bool   `json:"held,omitempty"`
	ApprovalPending bool   `json:"approval_pending,omitempty"`
	Uncertain       bool   `json:"uncertain,omitempty"`
}

// ReviewBatchItem pins a single original review and its task-scoped context.
type ReviewBatchItem struct {
	JobID        string    `json:"job_id"`
	TaskID       string    `json:"task_id"`
	ReceiptID    string    `json:"receipt_id"`
	Instructions string    `json:"instructions"`
	Context      []Message `json:"context"`
}

type Message struct {
	ID             string          `json:"id"`
	Sender         string          `json:"sender"`
	Role           string          `json:"role"`
	Text           string          `json:"text"`
	Attachments    []AttachmentRef `json:"attachments,omitempty"`
	GroupRecipient string          `json:"group_recipient,omitempty"`
}

type AttachmentRef struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	MediaType  string          `json:"media_type"`
	Path       string          `json:"path"`
	SourcePath string          `json:"source_path,omitempty"`
	InlineText *AttachmentText `json:"inline_text,omitempty"`
}

// AttachmentText is a bounded copy of an authorized stored text attachment.
type AttachmentText struct {
	SHA256 string `json:"sha256"`
	Text   string `json:"text"`
}

type LegacyAttachmentDeclarationInspector interface {
	LegacyAttachmentDeclarations(context.Context, []byte) ([]Attachment, bool)
}

type Result struct {
	Text        string       `json:"text"`
	Actions     []Action     `json:"actions"`
	Attachments []Attachment `json:"attachments"`
}

// Action is a proposal the service validates. ReplanFromTask appears only on an
// ordinary Root delegate and names the exact prior parent task whose blocked
// plan the operator explicitly asked to reconsider. PlanPredecessor cites an
// offered reconsideration row on queue_work_item or an offered retirement row
// on retire_plan_row. Neither field grants authority.
type RetainedCheckoutScope struct {
	SourceJob      string `json:"source_job"`
	AcceptedReport string `json:"accepted_report"`
	Worker         string `json:"worker"`
	RelativePath   string `json:"relative_path"`
}

type Action struct {
	ReceiptRevisionObserved       string                     `json:"receipt_revision_observed,omitempty"`
	ReceiptRevisionRequired       string                     `json:"receipt_revision_required,omitempty"`
	ReceiptRevisionExpectedResult string                     `json:"receipt_revision_expected_result,omitempty"`
	StandingGuidance              *StandingGuidanceSelection `json:"standing_guidance,omitempty"`

	RetainedCheckout           *RetainedCheckoutScope `json:"retained_checkout,omitempty"`
	ProductChoice              *ProductChoice         `json:"product_choice,omitempty"`
	TechnicalHold              bool                   `json:"technical_hold,omitempty"`
	CleanWorkspace             bool                   `json:"clean_workspace,omitempty"`
	ExternalIssueSource        string                 `json:"external_issue_source,omitempty"`
	ExternalIssueID            string                 `json:"external_issue_id,omitempty"`
	ExternalIssueRole          string                 `json:"external_issue_role,omitempty"`
	PlanKey                    string                 `json:"plan_key,omitempty"`
	IndependentProductReportID string                 `json:"independent_product_report_id,omitempty"`
	PlanDecisionEvidence       string                 `json:"plan_decision_evidence,omitempty"`
	PlanBlockedReason          string                 `json:"plan_blocked_reason,omitempty"`
	ReplanFromTask             string                 `json:"replan_from_task,omitempty"`
	PlanPredecessor            string                 `json:"plan_predecessor,omitempty"`
	BacklogIssueID             string                 `json:"backlog_issue_id,omitempty"`
	BacklogIssueRevision       string                 `json:"backlog_issue_revision,omitempty"`
	BacklogDisposition         string                 `json:"backlog_disposition,omitempty"`
	Effort                     string                 `json:"effort,omitempty"`
	Provider                   string                 `json:"provider,omitempty"`
	Type                       string                 `json:"type"`
	Model                      string                 `json:"model,omitempty"`
	Category                   string                 `json:"category,omitempty"`
	ModelReason                string                 `json:"model_reason,omitempty"`
	ReuseWorkspaceJob          string                 `json:"reuse_workspace_job,omitempty"`
	ReferenceIDs               []string               `json:"reference_ids,omitempty"`
	DependsOn                  []string               `json:"depends_on,omitempty"`
	ReplyTo                    string                 `json:"reply_to,omitempty"`
	Task                       string                 `json:"task,omitempty"`
	Project                    string                 `json:"project"`
	Title                      string                 `json:"title"`
	Body                       string                 `json:"body"`
	Recipient                  string                 `json:"recipient"`

	SavedSnapshotID       string `json:"saved_snapshot_id,omitempty"`
	SavedSnapshotRevision string `json:"saved_snapshot_revision,omitempty"`
	SavedSnapshotEvidence string `json:"saved_snapshot_evidence,omitempty"`
	SavedSnapshotIdentity string `json:"saved_snapshot_identity,omitempty"`
	SavedSnapshotCriteria string `json:"saved_snapshot_criteria,omitempty"`
}

type Attachment struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
}

// CapacityError means the provider positively rejected the effect before
// submission, so Execute with the same ID can be retried after RetryAfter.
type CapacityError struct {
	RetryAfter time.Duration
	Reason     string
}

func (e CapacityError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return "provider capacity unavailable before submission"
}

// WeeklyUsage is a provider-reported seven-day window. Reset may be absent.
type WeeklyUsage struct {
	Remaining int
	Reset     *int64
}

// WeeklyUsageReader is optional; unsupported or failed reads must return an error.
type WeeklyUsageReader interface {
	ReadWeeklyUsage(context.Context) (WeeklyUsage, error)
}

// StartNotification is optional evidence that a provider execution has begun.
type startNotificationKey struct{}

func WithStartNotification(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, startNotificationKey{}, f)
}
func NotifyStart(ctx context.Context) {
	if f, ok := ctx.Value(startNotificationKey{}).(func()); ok {
		f()
	}
}

// ErrStartWithheld means admission was revoked before a provider process began.
var ErrStartWithheld = errors.New("project start withheld")

// ErrProjectStop marks cancellation caused by an explicit project stop.
var ErrProjectStop = errors.New("project stop requested")

func StartCancellation(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), ErrProjectStop) {
		return ErrStartWithheld
	}
	return ctx.Err()
}

type startGateKey struct{}

func WithStartGate(ctx context.Context, gate func(func() error) error) context.Context {
	return context.WithValue(ctx, startGateKey{}, gate)
}
func HasStartGate(ctx context.Context) bool {
	gate, ok := ctx.Value(startGateKey{}).(func(func() error) error)
	return ok && gate != nil
}
func StartThroughGate(ctx context.Context, start func() error) error {
	checked := func() error {
		if ctx.Err() != nil {
			return StartCancellation(ctx)
		}
		return start()
	}
	if gate, ok := ctx.Value(startGateKey{}).(func(func() error) error); ok {
		return gate(checked)
	}
	return checked()
}

// CodexSetupStatus reports installation readiness, never authentication state.
type CodexSetupStatus struct {
	State, Source, Version, ManagedVersion, Message string
	CanSelectManaged, CanSelectOverride             bool
}
type CodexSourceSelector interface{ SelectSource(string) }

// LegacyReviewConflictInspector uses the configured jq to recognize one
// historical rejected result shape without exposing its content.
type LegacyReviewConflictInspector interface {
	IsLegacyReviewConflict(context.Context, []byte) bool
}

// LegacyTitledPlanningInspector recognizes a narrowly bounded rejected PO plan.
type LegacyTitledPlanningInspector interface {
	IsLegacyTitledPlanning(context.Context, []byte, string) bool
}
type LegacySafePlanningInspector interface {
	IsLegacySafePlanning(context.Context, []byte, string) bool
}
type LegacyMixedApprovalInspector interface {
	IsLegacyMixedApproval(context.Context, []byte, string) bool
}
type LegacyProgressInspector interface {
	IsLegacyProgress(context.Context, []byte, string, string) bool
}

type StrictProgressOnlyInspector interface {
	IsStrictProgressOnly(context.Context, []byte, string, string) bool
}
type LegacyParentPairInspector interface {
	LegacyParentPairs(context.Context, []byte, string) (string, string, string, string, bool)
}
type LegacyApprovalPlanningInspector interface {
	IsLegacyApprovalPlanning(context.Context, []byte, []byte, string) bool
}
type LegacyApprovedProgressInspector interface {
	LegacyApprovedProgress(context.Context, []byte, string) (string, string, bool)
}
type LegacyReceiptCorrectionInspector interface {
	IsLegacyReceiptCorrection(context.Context, []byte, string, string, string, string) bool
}
type LegacyStructuredHoldInspector interface {
	IsLegacyStructuredHold(context.Context, []byte) bool
}
type CodexSetup interface {
	StartSetup(context.Context)
	SetupStatus() CodexSetupStatus
	RetrySetup() bool
}

// LegacyChildReportInspector recognizes a narrowly scoped rejected child review.
type LegacyChildReportInspector interface {
	IsLegacyChildReport(context.Context, []byte, string, string) bool
}
type LegacyChildProgressInspector interface {
	IsLegacyChildProgress(context.Context, []byte, string, string) bool
}
type LegacyChildHoldProgressInspector interface {
	IsLegacyChildHoldProgress(context.Context, []byte, string) bool
}
type LegacyChildReusePlanningInspector interface {
	IsLegacyChildReusePlanning(context.Context, []byte, string, string) bool
}
type LegacyParentHoldProgressInspector interface {
	IsLegacyParentHoldProgress(context.Context, []byte, string) bool
}
type LegacyReceiptAttachmentInspector interface {
	IsLegacyReceiptAttachment(context.Context, []byte, string, string, string, string, string) bool
}

// LegacyChildGroupRecipientInspector recognizes the exact pre-apply room-recipient error.
type LegacyChildGroupRecipientInspector interface {
	IsLegacyChildGroupRecipient(context.Context, []byte, string, string) bool
}
