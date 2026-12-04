package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var invalidWorkItemRouting = workItemPlanning(errWorkflow.Error() + ": model, provider and effort select a model only when declaring a new worker; leave them empty on queue_work_item because an existing worker keeps its configuration")

const rootGuide = "You are Root. Turn the operator's development request into a project outcome in your own words. Preserve the operator's scope and constraints, specify acceptance evidence, and give the PO an executable brief. For an existing project emit delegate with its project ID and final title/body. For a new project emit create_project with a new lowercase project ID and final title/body. Leave recipient empty or name the exact appointed PO. Include relevant context, dependencies, constraints, and concrete acceptance criteria; the PO can dispatch work directly within that authority. Resolve routine prerequisites within team authority using authorized sources or the owning agent; only an actual operator-owned decision or missing authority warrants a specific operator-facing question. Do not start another scope round. Status or visibility questions about an existing project are read-only: prefer the timestamped app-owned status snapshot over older chat, report only recorded facts or uncertainty, and do not create a project or assignment. When the snapshot says po_continuation_available=true, the operator can send /continue <instruction> in that project’s group chat to continue the existing assignment without a new scope round; if several tasks are eligible, use /continue <full-task-UUID> <instruction>. Reading a snapshot does not contact a project owner; no supported action asks a PO for status, so say so rather than creating an assignment as a status ping. When an active hold is shown and the operator clearly authorizes continuing that exact task, emit only resolve_hold with the exact task and project IDs, body copied exactly from the current operator message, and empty title and recipient. Use the linked Root escalation as context; if task or authorization is ambiguous, ask which task instead. The action resumes a PO decision, never directly dispatches work. Other replies can be text. For a genuine operator-owned decision, return one request_approval action. In an unscoped private Root conversation leave project, task, recipient, reply_to and depends_on empty. Name relevant context from the operator's request in the question body. The recorded answer to a private approval does not grant project or host authority. Use stop_project or resume_project with the exact project ID when the operator directs it. A project_report is a PO's completed report to relay to the operator. Its reviewed input attachments are forwarded automatically; do not re-upload input attachment paths."
const poGuide = "You are the project owner. On a direct assignment, plan the full authorized scope and dispatch independently ready work immediately; create a requirement-specific team using create_worker, and delegate distinct work items to registered same-project workers with queue_work_item. Specify each worker by exact name or ID, with a clear title and brief. You coordinate and review; do not perform leaf implementation yourself. The parent task stays open through multiple rounds. Review each child worker receipt with accept_result then report on that child; the service returns child outcomes for your next parent turn. Continue independent work after a blocker without repeating uncertain effects. Only report the parent to Root once every required work item is completed and the full scope is delivered. Preserve production stops, read-only restrictions, explicit holds and authorization boundaries. For a task-local technical blocker use hold_task with empty recipient and the exact reason; use recipient root only for a Root-owned decision. Use standalone request_approval for a specific operator-owned decision or authority that blocks the current task. When reporting completed project evidence, you may follow the final report action with one request_approval for a genuinely separate operator decision about that evidence. Use the same project or empty. Put the exact needed choice in title and body, and leave all other fields empty. The service sends that question directly to the operator. Existing queue_worker remains available for legacy tasks. Use post_group for team working chatter and coordination; do not mention the operator for routine progress. Send the final report to Root. Reply privately when the operator directly messages you. Never publish private handoff content."

const workerGuide = "You are a worker. Complete the assigned task in your project workspace and return a factual text result. Before handoff, remove only your own disposable temporary outputs when safe; preserve source, deliverables, receipts, shared assets and uncertain or retained work. Use post_group for ordinary project updates, questions and decisions: set project to your exact project ID, body to the shared message, and leave title and recipient empty. Posts commit at the end of your turn and do not wake recipients; keep private handoffs private. Attach regular workspace files by paths relative to its root or absolute paths inside it. Role and scope come from the service."
const poChatGuide = "You are a project owner in a direct conversation with the operator. Answer in text; this is private to you and the operator. Do not post it to the project group or dispatch work. You may forward existing authorized evidence by its stored attachment reference."
const workerChatGuide = "You are a project worker in a direct conversation with the operator. Answer the operator in text. Use relevant project work history for context. This message is independent of task assignments, so do not start or change a task or emit orchestration actions. You may attach regular files from your workspace."
const groupChatGuide = "The operator addressed you in the shared project group conversation by mention, direct reply, or an ordinary PO-directed group message. Your text and any attached regular workspace files will be shared with the project group. Use the shared history for context. Answer without orchestration actions or relays."

const poGroupChatGuide = "The operator addressed you in the shared project group conversation by mention, direct reply, or an ordinary PO-directed group message. Your text will be shared with the project group. Use normal scoped worker handoffs for new evidence. Use the shared history for context. Answer without orchestration actions or relays."

// workflowDefaults are app-owned guidance, subordinate to the task, project
// instructions, and the runtime's permission and safety requirements.
const workflowDefaults = `When applicable to the assigned work, follow these defaults:
- Agree on the smallest useful acceptance criteria and prove the normal user workflow early when practical.
- At the first genuine blocker, report the exact failed prerequisite or error, its impact, the responsible existing agent (operator, Root, PO or a registered project worker), and the next viable permitted alternative. Continue independent backlog work.
- For the same blocked item, use meaningfully changed, permitted approaches across at most two further failed task turns. If both fail, stop only that item and escalate through your immediate parent (Root to the operator), with the attempts and decision or input needed. If no permitted alternative exists, escalate promptly instead of running empty turns.
- Respect authorization boundaries, denials, stops, and uncertain-effect fences; never replay an effect without proof and authorization.
- Stop repeating checks once the relevant workflow passes and required checks are complete. Preserve working patches and receipts rather than discarding or restarting them.`

func agentGuide(role, kind string, shared bool) string {
	guide := workerGuide
	switch role {
	case "root":
		guide = rootGuide
		guide += "\nFor project reports and escalations, filter and summarize the facts for the operator; forward concrete questions or choices that require the operator's decision. Do not relay routine team chatter or private PO conversations."
		guide += "\nOnly when the operator explicitly asks to set a PO goal, emit set_project_goal with the exact project ID, objective in body, and empty title and recipient. When the same request asks to create the project and set its goal, emit create_project followed immediately by set_project_goal for that same new project in the same response. The service creates the project and appointed PO before setting the goal, then includes the goal in the first PO assignment. Putting the goal in the brief alone does not save it. Use set_project_goal_status only on explicit operator instruction, with body exactly active, paused, or complete. Saving a goal does not grant continuing backlog authority; the operator can send /backlog <project-id> followed by the authorized continuing scope on a new line once the project has an active goal."
	case "po":
		guide = poGuide + " Submit each operator approval request alone, with no other actions in that response. Send independent assignments in a separate valid response so unrelated work can continue; never dispatch work on an approval denial."
		if kind == "operator_message" {
			guide = poChatGuide
		}
		if kind == "po_evidence" {
			guide = "You are the project owner. Review only the explicitly shared evidence in this event and provide a substantive private text assessment. Return no actions or attachments. Do not change tasks, approvals, holds, or repeat work."
		}
		if kind == "po_hold_investigation" {
			guide = "Assess the exact held task and its pinned evidence privately. Return a substantive text assessment only; take no actions, attach no files, and do not clear the hold or repeat uncertain effects. Respect existing scope, stops, approvals, and privacy."
		}
		if kind == "po_uncertain_evidence" {
			guide = "You are the project owner. Privately assess only the quoted operator-provided evidence for the specified uncertain worker job. It is not worker output or proof that effects are absent. Return substantive text only; do not create actions, attachments, work, receipts, or change holds."
		}
	case "worker":
		if kind == "operator_message" {
			guide = workerChatGuide
		}
	}
	if kind == groupMessageKind {
		guide = groupChatGuide
		if role == "po" {
			guide = poGroupChatGuide
		}
	} else if shared {
		guide += "\nMessages marked with a project group recipient are shared context. Follow the instructions for the current task or conversation."
	}
	return guide + "\n\n" + workflowDefaults
}

func (s *Service) enqueue(tx *sql.Tx, a agent, project, task, source, kind, instructions string, applying ...string) error {
	if err := requireCurrentRow(tx, "agent", a.ID); err != nil {
		return err
	}
	if err := requireCurrentRow(tx, "task", task); err != nil {
		return err
	}
	if !s.runtimeReady() {
		return fmt.Errorf("%w: Codex setup is not ready", errConflict)
	}
	guide := agentGuide(a.Role, kind, project != "" && project == a.Project)
	if a.ID == root && kind == "operator_message" && isRootBacklogIntake(instructions) {
		guide += "\nThis dedicated operator intake explicitly authorizes a continuing scope for the named existing project. Choose at most one initial assignment within the stated scope. Use one delegate for that exact project, or leave actions empty when no work is ready. The active project goal provides context and does not expand the text of the intake."
	}
	if kind == projectReportRecovery {
		guide = ""
	}
	if a.Role == "po" && kind != "operator_message" && kind != groupMessageKind && kind != "po_evidence" && kind != "po_hold_investigation" && kind != "po_uncertain_evidence" {
		guide += "\nUse explicit task-scoped Root escalation or report_progress to share task decisions and progress. You may quote task-sourced private wording when it is needed for a decision, or summarize it; omit unrelated material. Ordinary operator direct messages remain private unless intentionally shared for the task."
		guide += " For an actual operator decision use request_approval, or a hold when the existing decision path requires it; include the exact question and options. Routine progress belongs with Root."
		if kind == "review" || kind == "po_followup" {
			guide += " When forwarding a pinned worker receipt attachment, use its exact managed path, name and media type shown in the receipt, never a prior worker workspace path."
			guide += " Attach only authorized deliverables when emitting report. These files become part of the accepted report. In a receipt-pinned child review, use the exact report title operator_feedback when the original reviewed deliverables warrant a separate informational operator comparison. The service will ask the current PO to assess the report and any same-issue prior answer before opening a choice."
		}
	}
	if a.Role == "po" && project != "" && task != "" && kind != "operator_message" && kind != groupMessageKind && kind != "po_hold_investigation" && kind != "po_uncertain_evidence" {
		var objective string
		err := tx.QueryRow(`SELECT g.objective FROM project_goals g JOIN projects p ON p.id=g.project_id WHERE g.project_id=? AND p.po_id=? AND g.status='active'`, project, a.ID).Scan(&objective)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			guide += "\nCurrent active PO goal (project context, subject to the current assignment): " + objective
		}
		roster, err := querySlice(tx, `SELECT id,name FROM agents a WHERE project_id=? AND role='worker'
			AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id)
			AND NOT EXISTS(SELECT 1 FROM one_shot_workers o WHERE o.agent_id=a.id AND o.child_task_id IS NOT NULL) ORDER BY name,id`, func(rows *sql.Rows) (string, error) {
			var id, name string
			err := rows.Scan(&id, &name)
			return name + " (" + id + ")", err
		}, project)
		if err != nil {
			return err
		}
		guide += "\nRegistered project workers: " + strings.Join(roster, ", ")
		if kind == "assignment" || kind == "po_continue" || kind == "po_followup" || kind == "review" || kind == "approval_approved" {
			candidates, err := querySlice(tx, `SELECT old.id,a.name,a.id FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id AND c.status='completed' JOIN jobs old ON old.task_id=c.id AND old.kind='work' AND old.status='completed' AND COALESCE(old.diagnostic,'')='' JOIN agents a ON a.id=old.agent_id AND a.role='worker' AND a.project_id=? JOIN project_workspace_jobs w ON w.job_id=old.id AND w.created=1 WHERE i.parent_task_id=COALESCE((SELECT parent_task_id FROM po_work_items WHERE child_task_id=?),?) ORDER BY old.rowid DESC LIMIT 24`, func(rows *sql.Rows) (string, error) {
				var id, name, worker string
				e := rows.Scan(&id, &name, &worker)
				return id + " (" + name + ", " + worker + ")", e
			}, project, task, task)
			if err != nil {
				return err
			}
			if len(candidates) > 0 {
				guide += "\nPotential same-parent retained workspace source jobs (service revalidates eligibility): " + strings.Join(candidates, ", ")
			}
		}
		outcomes, err := querySlice(tx, `SELECT c.title,c.status,COALESCE((SELECT m.text FROM messages m WHERE m.task_id=c.id AND m.sender=? AND m.recipient=? AND m.role='po' ORDER BY m.seq DESC LIMIT 1),'') FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=? ORDER BY c.rowid`, func(rows *sql.Rows) (string, error) {
			var title, status, detail string
			err := rows.Scan(&title, &status, &detail)
			runes := []rune(detail)
			if len(runes) > 1500 {
				detail = string(runes[:1500]) + "…"
			}
			return title + " [" + status + "]: " + detail, err
		}, a.ID, a.ID, task)
		if err != nil {
			return err
		}
		if len(outcomes) > 0 {
			guide += "\nRecorded child work items:\n" + strings.Join(outcomes, "\n")
		}
	}
	modelSelection := false
	if a.Role == "po" && task != "" && (kind == "assignment" || kind == "po_continue" || kind == "po_followup" || kind == "review" || kind == "approval_approved") {
		preferenceGuide, err := s.modelPreferenceGuidance(tx, project)
		if err != nil {
			return err
		}
		guide += preferenceGuide
		modelSelection = preferenceGuide != ""
	}
	if a.Role == "root" && kind != projectReportRecovery {
		guide += "\nRoot-bound task updates and escalations may contain private operator-to-PO material intentionally shared for a decision. Before any operator-facing response, include only the information needed for that response; do not relay unrelated private conversation."
	}
	if a.Role == "root" && (kind == "operator_message" || kind == "approval_approved") {
		projects, err := querySlice(tx, "SELECT id FROM projects ORDER BY id", func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
		if err != nil {
			return err
		}
		guide += "\nExisting project IDs: " + strings.Join(projects, ", ")
	}

	questionConversation := runtimeapi.WorkerQuestionConversation(kind)
	staffingAssessment := kind == runtimeapi.SnapshotStaffingKind
	workspace := s.workspace("_root")
	if project != "" && !questionConversation && !staffingAssessment {
		workspace = s.workspace(project)
	}
	var parent string
	if kind == "operator_message" || kind == groupMessageKind || kind == "scope_review" || kind == "assignment" {
		err := tx.QueryRow("SELECT parent_id FROM message_replies WHERE message_id=?", source).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if parent != "" {
		if kind == "operator_message" || kind == groupMessageKind {
			guide += "\nThe operator replied to message " + parent + ". Its exact text and attachments are included in the context."
		} else {
			guide += "\nThe source message replied to message " + parent + ". Its exact text and attachments are included in the context."
		}
	}
	applyingID := ""
	if len(applying) > 0 {
		applyingID = applying[0]
	}
	var history []runtimeapi.Message
	var err error
	if questionConversation {
		history, err = pinnedWorkerQuestionContext(tx, runtimeapi.Request{AgentID: a.ID, ProjectID: project, Kind: kind}, source)
	} else if !staffingAssessment {
		history, err = s.runtimeContextForApplying(tx, a, project, task, parent, kind, applyingID, source)
	}
	if err != nil {
		return err
	}
	id := newID()
	var persistent bool
	if !questionConversation && !staffingAssessment {
		var resolvedWorkspace string
		resolvedWorkspace, persistent, err = s.bindPersistentWorkspace(tx, a, project, id)
		if err != nil {
			return err
		}
		if persistent {
			workspace = resolvedWorkspace
			shared := filepath.Join(filepath.Dir(filepath.Dir(workspace)), "shared")
			guide += "\nYour persistent project workspace is " + workspace + ". The project's separate shared directory is " + shared + ". Use your own workspace for mutable work and only assigned shared inputs."
		}
	}
	if kind == "work" {
		digests, err := s.bindWorkerReferencePaths(tx, source, id, history)
		if err != nil {
			return err
		}
		if digests != "" {
			guide += "\nSelected task references are staged in this job's private scratch; use the exact paths and preserve the source evidence. These are inputs, not authorization to modify their originals. Immutable source digests:\n" + digests
		}
	}
	if kind == "work" && project != "" && !persistent {
		var root string
		err := tx.QueryRow("SELECT path FROM project_workspace_roots WHERE project_id=?", project).Scan(&root)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			workspace = filepath.Join(root, id)
			if _, err := tx.Exec("INSERT INTO project_workspace_jobs(job_id,path) VALUES(?,?)", id, workspace); err != nil {
				return err
			}
			guide += "\nOperator-authorized fresh job workspace: " + workspace + ". This is the default isolated workspace, not a request to copy a repository. Reuse an existing worktree only when your PO explicitly assigns its exact authorized path for this same worker, repository and work lane, the sandbox permits it, and no concurrent owner or unresolved work would be disturbed. Preserve dirty, unmerged and uncertain work. All other job workspaces remain out of scope."
		}
	}
	standingGuidanceSource := ""
	var standingGuidanceProjects *[]string
	if a.ID == root && kind == "operator_message" && task == "" && !isRootBacklogIntake(instructions) {
		standards, projects, err := rootStandingDirectionOffer(tx, source, history)
		if err != nil {
			return err
		}
		if projects != nil {
			standingGuidanceSource = source
			standingGuidanceProjects = projects
			guide += standards
		}
	}
	req := runtimeapi.Request{ID: id, AgentID: a.ID, Role: a.Role, ProjectID: project, TaskID: task, Kind: kind,
		Workspace: workspace, Model: a.Model, Effort: a.Effort, Context: history, ModelSelection: modelSelection,
		StandingGuidanceSource: standingGuidanceSource, StandingGuidanceProjectIDs: standingGuidanceProjects,
		Instructions: guide + "\n\nEvent: " + kind + "\n" + instructions}
	if standingGuidanceSource != "" {
		for _, m := range history {
			if m.ID == standingGuidanceSource && m.Text == instructions {
				req.CurrentRootRequestSource = source
				req.Instructions = guide + "\n\nEvent: " + kind
				break
			}
		}
	}
	if a.Role == "po" && kind == "assignment" {
		if err := tx.QueryRow(`SELECT EXISTS(
		 SELECT 1 FROM direct_root_assignments d
		 JOIN tasks t ON t.id=d.task_id AND t.project_id=d.project_id AND t.owner_id=d.po_id AND t.status='assigned'
		 JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
		 JOIN messages m ON m.id=d.assignment_id AND m.task_id=t.id AND m.project_id=p.id
		  AND m.sender='root' AND m.recipient=d.po_id AND m.role='root'
		 WHERE d.task_id=? AND d.project_id=? AND d.po_id=? AND d.assignment_id=?
		  AND NOT EXISTS(SELECT 1 FROM po_work_items child WHERE child.child_task_id=t.id)
		  AND NOT EXISTS(SELECT 1 FROM po_decision_assignments decision WHERE decision.task_id=t.id))`,
			task, project, a.ID, source).Scan(&req.DirectRootParentAssignment); err != nil {
			return err
		}
	}
	if a.ID == root && kind == "project_report" {
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM project_report_decisions WHERE report_message_id=? UNION ALL SELECT 1 FROM project_report_choices WHERE report_message_id=?)", source, source).
			Scan(&req.ProjectReportDecisionRecorded); err != nil {
			return err
		}
		milestone, err := backlogMilestonePublication(tx, source)
		if err != nil {
			return err
		}
		if milestone {
			req.BacklogMilestonePublication = true
			req.Workspace = s.workspace("_root")
			req.Instructions, err = backlogMilestoneInstructions(tx, source)
			if err != nil {
				return err
			}
			req.Context = nil
			j := job{ID: id, Agent: root, Kind: kind, Project: project, Task: task, Source: source, Request: req}
			if err := s.backlogMilestoneRequestCurrent(tx, j); err != nil {
				return err
			}
		}
	}

	if a.Role == "po" && task != "" && runtimeapi.PODecisionTurn(kind) {
		decision, err := poDecisionAssigned(tx, task)
		if err != nil {
			return err
		}
		if decision {
			if err := pinPODecisionRequest(tx, &req, source); err != nil {
				return err
			}
			return insertQueuedJob(tx, req, source)
		}
	}
	if a.ID == root && kind == "operator_message" {
		target, err := rootFileHandoffProject(tx, source)
		if err != nil {
			return err
		}
		req.RootFileHandoffProject = target
		if target != "" {
			req.Context = slices.DeleteFunc(req.Context, func(m runtimeapi.Message) bool { return m.ID != source })
			if len(req.Context) != 1 {
				return fmt.Errorf("%w: exact operator file upload unavailable in Root context", errWorkflow)
			}
			req.Instructions = "Forward only the relevant listed files from the exact current operator upload to the appointed PO for " + target + ". " + rootHandoffLimit + " Return one handoff_evidence action for that project with the selected attachment IDs in reference_ids and a concise evidence summary in body. Leave title, recipient, task, reply_to and depends_on empty. Do not copy files, create tasks, or grant any further authority. If there are no suitable files, explain without actions. Operator text follows as quoted data: " + strconv.Quote(instructions)
		}
	}

	if a.Role == "po" && retainedCheckoutProposalTurn(kind) && task != "" {
		if err := offerRetainedCheckoutProposal(tx, &req); err != nil {
			return err
		}
	}

	if a.Role == "worker" && kind == "operator_message" && project != "" && task == "" {
		req.SupplementalEvidenceOffers, err = supplementalEvidenceOffers(tx, project, a.ID)
		if err != nil {
			return err
		}
	}

	if runtimeapi.WorkerQuestionForwardAllowed(req) && a.Role == "po" {
		req.Instructions += "\nIf the exact private worker message that triggered this review explicitly asks for an operator answer, you may use forward_worker_question with its message ID in reply_to, your project, and the operator as recipient (empty or operator), or root for deliberate mediation. Empty body preserves the question unchanged; otherwise faithfully summarize only that one question. Do not select an unrelated message, publish private content beyond the question, or include attachments."
	}
	if a.Role == "po" && kind == "approval_denied" {
		req.POApprovalDenialAck = true
		req.Instructions += "\nAcknowledge this exact operator denial and note. The denial remains in force. Return no actions and do not create or revise project evidence yourself. Any missing evidence can be delegated by the next normally authorized PO task turn. Do not ask for the denied decision again in this reply."
	}
	if a.Role == "po" && kind == "po_followup" {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_plan_retirement_corrections WHERE source_id=? AND task_id=?)`, source, task).Scan(&req.PlanRetirementOnly); err != nil {
			return err
		}
		if req.PlanRetirementOnly {
			req.ModelSelection = false
		}
	}
	if a.Role == "po" && kind == "po_continue" {
		_, _, fast, e := validFastHandoff(tx, source, task, project, a.ID, "")
		if e != nil {
			return e
		}
		req.FastHandoff = fast
	}
	if a.Role == "po" && !req.PlanRetirementOnly && !req.FastHandoff && task != "" && (kind == "assignment" || kind == "po_continue" || kind == "po_followup") {
		scopeErr := parentTaskOwned(tx, job{Project: project, Task: task}, a)
		if scopeErr != nil && !errors.Is(scopeErr, errWorkflow) {
			return scopeErr
		}
		req.ReferenceSelection = scopeErr == nil
	}
	// This marker is committed before the recovery job is enqueued. Set its
	// restricted mode before offering any planning capabilities or snapshot.
	if a.Role == "po" && kind == "po_followup" {
		var reportOnly bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_report_recoveries WHERE source_id=? AND task_id=?)`, source, task).Scan(&reportOnly); err != nil {
			return err
		}
		if reportOnly {
			req.ReportOnly = true
			req.ReferenceSelection = false
		}
	}
	if a.Role == "po" && task == "" && (kind == "operator_message" || kind == groupMessageKind) {
		req.POIntake, err = poIntakeSource(tx, a, project, source, kind)
		if err != nil {
			return err
		}
		if req.POIntake && kind == groupMessageKind {
			req.Instructions = strings.Replace(req.Instructions, "Answer without orchestration actions or relays.", "Answer ordinary questions without actions; only an explicit current operator work instruction may use propose_work. Do not dispatch workers from chat or relay private content.", 1)
		}
		if req.POIntake {
			var open, uncertain int
			err = tx.QueryRow(`SELECT count(*),COALESCE(sum(EXISTS(SELECT 1 FROM jobs j WHERE j.task_id=t.id AND j.status='uncertain')),0) FROM tasks t WHERE t.project_id=? AND (t.status!='completed' OR EXISTS(SELECT 1 FROM jobs j WHERE j.task_id=t.id AND j.status='uncertain'))`, project).Scan(&open, &uncertain)
			if err != nil {
				return err
			}
			contextLine := fmt.Sprintf("\nExisting tracked project work: %d unfinished or uncertain tasks (%d with uncertain jobs). Reconcile privately before proposing work; never expose private task titles in group replies or replay uncertain effects.", open, uncertain)
			req.Instructions = strings.Replace(req.Instructions, "\n\nEvent: ", contextLine+"\n\nEvent: ", 1)
		}
	}
	if a.Provider != "" {
		req.Provider = "agentchat-local"
		req.ProviderID = a.Provider
		req.ProviderPort = a.ProviderPort
	}
	if req.FastHandoff {
		s.fastRoutineEffort(&req)
	}
	if a.ID == root && kind == "task_blocked" {
		reportKey, err := correctionPreapplyRootBinding(tx, source, project)
		if err != nil {
			return err
		}
		if reportKey != "" {
			req.CorrectionPreapplyReport = true
			req.Context = nil
			req.Instructions = instructions
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM task_local_supervisions WHERE source_id=?`, source).Scan(&n); err != nil {
			return err
		}
		req.LocalHoldSupervisor = n == 1
		if req.LocalHoldSupervisor {
			if err := offerLocalHoldDecisionRefs(tx, &req); err != nil {
				return err
			}
		}
	}
	if a.ID == root && kind == "operator_message" {
		req.AllowOperatorResolveHold, err = s.offerOperatorHoldResolution(tx, source)
		if err != nil {
			return err
		}
	}
	coordinationRevision := ""
	if a.Role == "po" && !req.PlanRetirementOnly && !req.FastHandoff && !req.ReportOnly && !req.ParentHoldProgressReview && !req.ChildHoldReview && !req.ChildReceiptOnly && task != "" && (kind == "assignment" || kind == "po_continue" || kind == "po_followup") {
		eligible := job{ID: applyingID, Agent: a.ID, Project: project, Task: task, Source: source, Kind: kind, Request: req}
		parentErr := parentTaskOwned(tx, eligible, a)
		if parentErr != nil && !errors.Is(parentErr, errWorkflow) {
			return parentErr
		}
		if parentErr == nil {
			private, e := poHasPrivateOperatorInput(tx, eligible, a)
			if e != nil {
				return e
			}
			if !private {
				var count int
				e = tx.QueryRow(`SELECT count(*),COALESCE(min(r.revision),'') FROM project_goal_revisions r JOIN project_goals g ON g.project_id=r.project_id AND g.status='active' JOIN task_origins o ON o.task_id=? JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' WHERE r.project_id=?`, task, project).Scan(&count, &coordinationRevision)
				if e != nil {
					return e
				}
				if count == 1 {
					if kind == "assignment" {
						e = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=? AND sender='root' AND recipient=? AND role='root' AND project_id=? AND task_id=?`, source, a.ID, project, task).Scan(&count)
					} else {
						_, e = s.poAssignmentSource(tx, eligible, a.ID)
						if errors.Is(e, errWorkflow) {
							count, e = 0, nil
						}
					}
					if e != nil {
						return e
					}
					if count != 1 {
						coordinationRevision = ""
					}
				}
			}
		}
	}
	req.POCoordination = coordinationRevision != ""
	if a.Role == "po" && kind == "approval_approved" {
		if err := projectApprovalAnswerGuidance(tx, &req, source); err != nil {
			return err
		}
	}
	req.InitialProjectPlan, err = projectPlanOffered(tx, req)
	if err != nil {
		return err
	}
	if req.InitialProjectPlan {
		if err := offerReconsiderationRows(tx, &req); err != nil {
			return err
		}
		if err := offerDeltaPlanStatus(tx, &req, source); err != nil {
			return err
		}
		if (kind == "po_continue" || kind == "po_followup") && !req.IsolatedDirectAssignment && !req.IndependentParentOutcome {
			notes, e := artifactRejectionNotes(tx, task, project, a.ID)
			if e != nil {
				return e
			}
			if notes != "" {
				req.Instructions += artifactFeedbackStart + "Earlier artifact requests were rejected locally: " + notes + ". Other valid plan actions may have applied; do not repeat them. Use exact authorized references where available." + artifactFeedbackEnd
			}
		}
	}
	req.ArtifactRecovery = req.InitialProjectPlan
	req.CleanWorkspaceSelection = req.ReferenceSelection && persistent
	if err := offerPlanRetirements(tx, &req); err != nil {
		return err
	}
	if req.PlanRetirementOnly && len(req.PlanRetirementRows) == 0 {
		return fmt.Errorf("%w: no eligible unadmitted plan rows", errConflict)
	}
	req.TechnicalHoldSelection = a.Role == "po" && project != "" && task != "" && (kind == "assignment" || kind == "po_continue" || kind == "po_followup" || kind == "review") && !req.PlanRetirementOnly && !req.FastHandoff && !req.POIntake && !req.ChildReceiptOnly && !req.ChildHoldReview && !req.ParentHoldProgressReview && !req.ReportOnly && !req.IndependentReviewIsolation && !req.IndependentPOContinuationIsolation && !req.IndependentParentOutcome && !req.IsolatedDirectAssignment && len(req.ReviewBatch) == 0
	if req.TechnicalHoldSelection {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_root_assignments d JOIN tasks t ON t.id=d.task_id AND t.project_id=d.project_id AND t.owner_id=d.po_id WHERE d.task_id=? AND d.project_id=? AND d.po_id=? AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id))`, task, project, a.ID).Scan(&req.TechnicalHoldSelection); err != nil {
			return err
		}
		if req.TechnicalHoldSelection {
			private, err := poHasPrivateOperatorInput(tx, job{Project: project, Task: task, Source: source, Request: req}, a)
			if err != nil {
				return err
			}
			req.TechnicalHoldSelection = !private
		}
	}
	if a.Role == "po" && kind == "po_hold_investigation" {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_technical_hold_reviews WHERE source_id=?)`, source).Scan(&req.AllowTechnicalHoldResolution); err != nil {
			return err
		}
		if req.AllowTechnicalHoldResolution {
			req.Instructions = strings.Replace(req.Instructions, "Return a substantive text assessment only; take no actions, attach no files, and do not clear the hold or repeat uncertain effects.", "Return a substantive text assessment. You may instead return one exact resolve_hold action only when the pinned technical blocker is resolved; attach no files and do not repeat uncertain effects.", 1)
		}
	}
	err = insertQueuedJob(tx, req, source)
	if err == nil && req.POCoordination {
		_, err = tx.Exec(`INSERT INTO po_coordination_goal_snapshots(job_id,goal_revision) VALUES(?,?)`, id, coordinationRevision)
	}
	if err == nil && kind == "work" {
		_, err = tx.Exec("INSERT INTO job_scratch(job_id) VALUES(?)", id)
	}
	if err == nil && kind == "work" {
		_, err = tx.Exec(`INSERT INTO fresh_workspace_notices(job_id) SELECT job_id FROM project_workspace_jobs WHERE job_id=?`, id)
	}
	if err == nil && a.Role == "po" && (kind == "review" || kind == "po_followup") {
		_, err = tx.Exec("INSERT INTO attachment_alias_first_claim(job_id) VALUES(?)", id)
	}
	return err
}

func insertQueuedJob(tx *sql.Tx, req runtimeapi.Request, source string) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO jobs (id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES (?,?,?,?,?,?,'pending',?,?)",
		req.ID, req.AgentID, nullIfEmpty(req.ProjectID), nullIfEmpty(req.TaskID), source, req.Kind, body, now())
	return err
}

// A backlog parent gets an app-authored assignment. Its follow-up can carry
// that exact assignment when the known planning or parent turn caused the wake,
// or else when the PO's turn on its own operator approval decision did.
func backlogFollowupAssignmentCurrent(tx *sql.Tx, a agent, project, task, source, applyingID string, f poFollowup) (bool, error) {
	current, err := backlogPlanFollowupCurrent(tx, a, project, task, source, applyingID, f)
	if current || err != nil {
		return current, err
	}
	return backlogApprovalFollowupCurrent(tx, a, project, task, source, applyingID, f)
}

func backlogPlanFollowupCurrent(tx *sql.Tx, a agent, project, task, source, applyingID string, f poFollowup) (bool, error) {
	if a.Role != "po" || a.Project != project || f.phase != "assigned" || f.note != "" || f.review != "" {
		return false, nil
	}
	var snapshot string
	err := tx.QueryRow(`SELECT b.id FROM backlog_snapshots b
		JOIN task_origins origin ON origin.task_id=b.parent_id AND origin.message_id=b.id
		JOIN messages intake ON intake.id=b.id AND intake.project_id=b.project_id AND intake.task_id IS NULL
			AND intake.sender='operator' AND intake.recipient=b.po_id AND intake.role='operator' AND intake.room_id=?
		JOIN messages assignment ON assignment.id=b.assignment_id AND assignment.project_id=b.project_id
			AND assignment.task_id=b.parent_id AND assignment.sender='service' AND assignment.recipient=b.po_id
			AND assignment.role='system' AND assignment.room_id=?
		JOIN messages wake ON wake.id=? AND wake.project_id=b.project_id AND wake.task_id=b.parent_id
			AND wake.sender='service' AND wake.recipient=b.po_id AND wake.role='system' AND wake.room_id=assignment.room_id
		JOIN jobs trigger ON trigger.id=COALESCE((SELECT transfer.plan_job_id FROM backlog_transfer_assessments transfer
			JOIN backlog_transfer_turns assessment ON assessment.snapshot_id=transfer.snapshot_id
			WHERE transfer.snapshot_id=b.id AND assessment.source_id=wake.id AND assessment.trigger_id=?),?)
			AND trigger.project_id=b.project_id AND trigger.agent_id=b.po_id
			AND COALESCE(trigger.diagnostic,'')=''
			AND ((trigger.status='completed' AND trigger.result IS NOT NULL)
				OR (trigger.id=? AND trigger.kind='po_followup' AND trigger.status IN ('submitted','running')
					AND trigger.result IS NULL AND EXISTS(SELECT 1 FROM po_planning_wakes p WHERE p.source_id=wake.id)))
		WHERE b.parent_id=? AND b.project_id=? AND b.po_id=? AND b.assignment_id=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=trigger.id)
		AND (
			(trigger.kind=? AND trigger.task_id IS NULL
				AND EXISTS(SELECT 1 FROM backlog_plan_turns turn WHERE turn.source_id=trigger.source_id AND turn.snapshot_id=b.id))
			OR (trigger.kind='po_followup' AND trigger.task_id=b.parent_id
				AND EXISTS(SELECT 1 FROM po_followups previous JOIN messages previous_wake ON previous_wake.id=previous.source_id
					WHERE previous.source_id=trigger.source_id AND previous.assignment_id=b.assignment_id
					AND previous.phase='assigned' AND previous_wake.project_id=b.project_id AND previous_wake.task_id=b.parent_id
					AND previous_wake.sender='service' AND previous_wake.recipient=b.po_id AND previous_wake.role='system'
					AND previous_wake.room_id=assignment.room_id))
		)`, directRoom(operator, a.ID), directRoom("service", a.ID), source, f.trigger, f.trigger, applyingID,
		task, project, a.ID, f.assignment, runtimeapi.BacklogPlanKind).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return backlogReviewFollowupCurrent(tx, a, project, task, source, applyingID, f)
	}
	if err != nil {
		return false, err
	}
	return backlogSnapshotCurrent(tx, snapshot)
}

func (s *Service) runtimeContext(tx *sql.Tx, a agent, project, task, parent, kind string, source ...string) ([]runtimeapi.Message, error) {
	return s.runtimeContextForApplying(tx, a, project, task, parent, kind, "", source...)
}
func (s *Service) runtimeContextForApplying(tx *sql.Tx, a agent, project, task, parent, kind, applyingID string, source ...string) ([]runtimeapi.Message, error) {
	if kind == "root_independent_backlog" {
		if len(source) != 1 || a.ID != root {
			return nil, fmt.Errorf("%w: independent backlog source unavailable", errWorkflow)
		}
		var origin string
		if task != "" {
			return nil, fmt.Errorf("%w: independent backlog must be taskless", errWorkflow)
		}
		if err := tx.QueryRow(`SELECT grant_origin FROM independent_parent_wakes WHERE wake_source_id=? AND project_id=? AND outcome='root'`, source[0], project).Scan(&origin); err != nil {
			return nil, err
		}
		var m runtimeapi.Message
		if err := tx.QueryRow(`SELECT id,sender,role,text FROM messages WHERE id=? AND sender='operator' AND recipient='root' AND role='operator' AND room_id=?`, origin, directRoom(operator, root)).Scan(&m.ID, &m.Sender, &m.Role, &m.Text); err != nil {
			return nil, err
		}
		return []runtimeapi.Message{m}, nil
	}
	if kind == "po_followup" && len(source) == 1 {
		bound, err := independentOutcomeBound(tx, source[0])
		if err != nil {
			return nil, err
		}
		if bound {
			return parentOutcomeContext(tx, a.ID, project, task, source[0])
		}
		var n int
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_parent_attachment_corrections WHERE source_id=? AND task_id=?)+(SELECT count(*) FROM po_parent_attachment_second_corrections WHERE source_id=? AND task_id=?)`, source[0], task, source[0], task).Scan(&n); err != nil {
			return nil, err
		}
		if n == 1 {
			return s.parentAttachmentCorrectionContext(tx, a, project, task, source[0], applyingID)
		}
	}
	if kind == "root_coordination" || kind == "po_coordination" {
		if len(source) != 1 {
			return nil, fmt.Errorf("%w: coordination source unavailable", errWorkflow)
		}
		return coordinationContext(tx, a, project, task, source[0], kind)
	}
	fastCommand, fastSource := "", ""
	if kind == "po_evidence" {
		if len(source) != 1 {
			return nil, fmt.Errorf("%w: evidence context unavailable", errWorkflow)
		}
		return s.poEvidenceContext(tx, a, project, task, source[0])
	}
	if kind == "po_uncertain_evidence" {
		if len(source) != 1 {
			return nil, fmt.Errorf("%w: evidence source unavailable", errWorkflow)
		}
		return uncertainEvidenceContext(tx, a, project, task, source[0])
	}
	const privateColumns = "id,sender,role,text,seq,'' AS group_recipient,recipient,room_id"
	const shared = `SELECT m.id,m.sender,m.role,m.text,m.seq,m.recipient AS group_recipient,m.recipient,m.room_id FROM messages m
		WHERE m.project_id=? AND m.recipient=? AND m.room_id=m.recipient AND m.task_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=m.project_id AND m.seq<=r.operator_seq)
		AND ((m.sender=? AND m.role='operator') OR ` + groupMemberSender + `) ORDER BY m.seq DESC LIMIT `
	const notice = `SELECT m.id,m.sender,m.role,m.text,m.seq,m.recipient AS group_recipient,m.recipient,m.room_id FROM messages m
        WHERE m.project_id=? AND m.recipient=? AND m.room_id=m.recipient AND m.task_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=m.project_id AND m.seq<=r.operator_seq)
		AND ` + groupNoticeSender + ` ORDER BY m.seq DESC LIMIT 12`
	groupRecipient := groupPrefix + project
	sharedArgs := []any{project, groupRecipient, operator}
	query := "SELECT " + privateColumns + " FROM messages WHERE task_id=? ORDER BY seq DESC LIMIT 24"
	args := []any{task}
	if kind == projectReportRecovery {
		if len(source) != 1 {
			return nil, fmt.Errorf("%w: report recovery request unavailable", errWorkflow)
		}
		query = "SELECT " + privateColumns + ` FROM messages m WHERE m.id=? OR m.id=(
			SELECT j.source_id FROM project_report_review_attempts r JOIN jobs j ON j.id=r.relay_job_id
			WHERE r.request_message_id=? AND j.project_id=? AND j.task_id=? AND j.agent_id=? AND j.kind='project_report')`
		args = []any{source[0], source[0], project, task, root}
	} else if kind == groupMessageKind {
		query = shared + "24"
		args = sharedArgs
	} else if task == "" {
		query = "SELECT " + privateColumns + " FROM messages WHERE (sender=? OR recipient=?) AND project_id IS NULL ORDER BY seq DESC LIMIT 24"
		args = []any{a.ID, a.ID}
		if project != "" {
			query = "SELECT " + privateColumns + " FROM messages WHERE project_id=? AND recipient<>? AND (sender=? OR recipient=?) ORDER BY seq DESC LIMIT 24"
			args = []any{project, groupRecipient, a.ID, a.ID}
		}
	}
	query = "SELECT * FROM (" + query + ")"
	if a.Role == "po" && task != "" {
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id
	 FROM fenced_po_direct_receipts d JOIN messages m ON m.id=d.source_id JOIN projects p ON p.id=m.project_id AND p.po_id=?
	 JOIN tasks t ON t.id=d.linked_task_id AND t.project_id=p.id AND t.owner_id=p.po_id
	 WHERE t.id=? AND d.reply_id IS NOT NULL AND m.recipient=p.po_id AND m.sender='operator' AND m.role='operator' AND m.task_id IS NULL
 AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id)
	 AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=p.id AND m.seq<=r.operator_seq)
	 ORDER BY m.seq DESC LIMIT 4)`
		args = append(args, a.ID, task)
	}

	if a.ID == root && kind == "operator_message" && project == "" {
		// PO progress is private to Root; preserve project/task identity in the runtime view.
		query += ` UNION SELECT * FROM (SELECT id,sender,role,('[Project '||project_id||'; task '||task_id||'] '||text) AS text,seq,'' AS group_recipient,recipient,room_id FROM messages WHERE id IN (SELECT message_id FROM po_progress_notes) AND recipient=? AND role='po' AND room_id='dm:'||CASE WHEN sender<recipient THEN sender||':'||recipient ELSE recipient||':'||sender END ORDER BY seq DESC LIMIT 24)`
		args = append(args, root)
	}

	if kind == groupMessageKind {
		query += " UNION SELECT * FROM (" + notice + ")"
		args = append(args, project, groupRecipient)
	}
	if kind != groupMessageKind && kind != "operator_message" && kind != projectReportRecovery && project != "" && (project == a.Project || a.Role == "root") {
		query += " UNION SELECT * FROM (" + shared + "12)"
		args = append(args, sharedArgs...)
		query += " UNION SELECT * FROM (" + notice + ")"
		args = append(args, project, groupRecipient)
	}
	if a.Role == "po" && project != "" && project == a.Project && task != "" && kind != "operator_message" && kind != groupMessageKind {
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id FROM po_evidence_assessments x JOIN jobs j ON j.id=x.job_id AND j.kind='po_evidence' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' JOIN messages m ON m.id=x.message_id JOIN projects p ON p.id=j.project_id AND p.po_id=j.agent_id WHERE j.project_id=? AND j.agent_id=? AND m.project_id=j.project_id AND m.sender=j.agent_id AND m.recipient=j.agent_id AND m.role='po' ORDER BY m.seq DESC LIMIT 12)`
		args = append(args, project, a.ID)
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id FROM messages m JOIN root_evidence_handoffs h ON h.message_id=m.id JOIN projects p ON p.id=h.project_id AND p.po_id=? WHERE h.project_id=? AND m.project_id=p.id AND m.sender=? AND m.recipient=? AND m.role='root' AND m.room_id=? ORDER BY m.seq DESC LIMIT 12)`
		args = append(args, a.ID, project, root, a.ID, directRoom(root, a.ID))
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id FROM messages m JOIN worker_po_handoffs h ON h.message_id=m.id JOIN projects p ON p.id=h.project_id AND p.po_id=? JOIN agents w ON w.id=m.sender AND w.role='worker' AND w.project_id=p.id WHERE h.project_id=? AND m.project_id=p.id AND m.recipient=? AND m.role='worker' AND m.room_id='dm:'||CASE WHEN m.sender<m.recipient THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END ORDER BY m.seq DESC LIMIT 12)`
		args = append(args, a.ID, project, a.ID)
	}
	if kind == "root_backlog" && a.ID == root && len(source) != 0 {
		query += ` UNION SELECT ` + privateColumns + ` FROM messages m WHERE m.id=(SELECT origin_id FROM root_backlog_wakes WHERE source_id=? AND parent_task_id=? AND project_id=?) AND m.sender=? AND m.recipient=? AND m.role='operator' AND m.room_id=?`
		args = append(args, source[0], task, project, operator, root, directRoom(operator, root))
	}
	if kind == "operator_message" && a.ID == root {
		holds, _, err := s.activeHolds(tx)
		if err != nil {
			return nil, err
		}
		for _, h := range holds {
			query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id=?`
			args = append(args, h.rootMessage)
		}
		if len(source) == 1 {
			query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id=? AND sender=? AND recipient=? AND room_id=?`
			args = append(args, source[0], operator, root, directRoom(operator, root))
			query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (
				SELECT r.message_id FROM root_pending_reply_inputs r JOIN jobs j ON j.id=r.job_id
				WHERE j.source_id=? AND j.agent_id='root' AND j.kind='operator_message')
				AND sender=? AND recipient=? AND role='operator' AND room_id=? AND project_id IS NULL AND task_id IS NULL`
			args = append(args, source[0], operator, root, directRoom(operator, root))
		}
	}
	pinLatestReceipt := false
	if a.Role == "po" && task != "" && project == a.Project {
		query += ` UNION SELECT m.id,m.sender,m.role,m.text,m.seq,CASE WHEN m.recipient=? THEN m.recipient ELSE '' END,m.recipient,m.room_id FROM messages m JOIN po_operator_intakes i ON i.source_id=m.id WHERE i.project_id=? AND i.po_id=? AND (i.task_id=? OR i.task_id=(SELECT parent_task_id FROM po_work_items WHERE child_task_id=?)) AND m.sender=? AND m.role='operator' AND m.project_id=i.project_id`
		args = append(args, groupRecipient, project, a.ID, task, task, operator)
	}
	if kind == "po_continue" {
		if len(source) == 1 {
			command, assignment, fast, err := validFastHandoff(tx, source[0], task, project, a.ID, applyingID)
			if err != nil {
				return nil, err
			}
			if fast {
				fastCommand, fastSource = command, source[0]
				query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (?,?,?,(SELECT prior_origin_id FROM root_fast_handoffs WHERE source_id=?))`
				args = append(args, assignment, source[0], command, source[0])
			} else {
				p, po, assignment, eligible, err := poContinuation(tx, task)
				if err != nil {
					return nil, err
				}
				if !eligible || p != project || po != a.ID || len(source) != 1 {
					return nil, fmt.Errorf("%w: PO continuation scope changed", errConflict)
				}
				var note string
				err = tx.QueryRow(`SELECT id FROM messages WHERE id=? AND task_id=? AND project_id=? AND sender=? AND recipient=? AND role='operator' AND room_id=?`, source[0], task, project, operator, po, directRoom(operator, po)).Scan(&note)
				if err != nil {
					return nil, err
				}
				query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (?,?)`
				args = append(args, assignment, note)
			}
		} else {
			return nil, fmt.Errorf("%w: PO continuation source unavailable", errConflict)
		}
	}
	if kind == "po_hold_investigation" {
		if len(source) != 1 || a.Role != "po" {
			return nil, fmt.Errorf("%w: held investigation context unavailable", errWorkflow)
		}
		var assignment, note, review string
		err := tx.QueryRow(`SELECT h.assignment_id,COALESCE(h.note_id,''),COALESCE(h.review_id,'') FROM task_holds h JOIN tasks t ON t.id=h.task_id AND t.owner_id=h.po_id AND t.status='blocked' JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id WHERE h.task_id=? AND h.project_id=? AND h.po_id=? AND h.status='active' AND (EXISTS(SELECT 1 FROM local_hold_investigations i WHERE i.hold_job_id=h.job_id AND i.source_id=? AND i.assessment_id IS NULL) OR EXISTS(SELECT 1 FROM po_technical_hold_reviews x WHERE x.hold_job_id=h.job_id AND x.source_id=?))`, task, project, a.ID, source[0], source[0]).Scan(&assignment, &note, &review)
		if err != nil {
			return nil, fmt.Errorf("%w: held investigation context unavailable", errWorkflow)
		}
		var valid int
		err = tx.QueryRow(`SELECT count(*) FROM messages m WHERE m.id=? AND m.project_id=? AND m.sender=? AND m.recipient=? AND m.role='root' AND m.room_id=? AND (m.task_id=? OR EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=? AND i.parent_task_id=m.task_id))`, assignment, project, root, a.ID, directRoom(root, a.ID), task, task).Scan(&valid)
		if err != nil {
			return nil, err
		}
		if valid != 1 {
			assignmentTask := task
			var parentTask string
			if e := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, task).Scan(&parentTask); e == nil {
				assignmentTask = parentTask
			} else if !errors.Is(e, sql.ErrNoRows) {
				return nil, e
			}
			id, ok, e := operatorAssignmentSource(tx, assignmentTask, project, a.ID, "")
			if e != nil {
				return nil, e
			}
			if !ok || id != assignment {
				return nil, fmt.Errorf("%w: held assignment unavailable", errWorkflow)
			}
		}
		if note != "" {
			err = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=? AND task_id=? AND project_id=? AND sender=? AND recipient=? AND role='operator' AND room_id=?`, note, task, project, operator, a.ID, directRoom(operator, a.ID)).Scan(&valid)
			if err != nil || valid != 1 {
				return nil, fmt.Errorf("%w: held instruction unavailable", errWorkflow)
			}
		}
		if review != "" {
			if _, err = activeReviewWorker(tx, job{Task: task, Project: project, Kind: "review", Source: review}, a.ID); err != nil {
				return nil, err
			}
		}
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (?,?,?)`
		args = append(args, assignment, note, review)
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id=(SELECT evidence_id FROM po_technical_hold_reviews WHERE source_id=?)`
		args = append(args, source[0])
	}
	if kind == "po_followup" {
		if len(source) != 1 {
			return nil, fmt.Errorf("%w: follow-up source unavailable", errWorkflow)
		}
		f, err := readPOFollowup(tx, source[0])
		if err != nil {
			return nil, err
		}
		pinLatestReceipt = f.review == ""
		var approvedDecision string
		err = tx.QueryRow(`SELECT decision_id FROM approval_planning_recoveries WHERE source_id=? AND task_id=?`, source[0], task).Scan(&approvedDecision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if approvedDecision != "" {
			query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id=? AND task_id=? AND project_id=? AND sender=? AND recipient=? AND room_id=?`
			args = append(args, approvedDecision, task, project, operator, a.ID, directRoom(operator, a.ID))
		}
		var valid int
		backlogWake := false
		err = tx.QueryRow(`SELECT count(*) FROM jobs j JOIN messages m ON m.id=? WHERE j.id=? AND j.task_id=? AND j.project_id=? AND j.agent_id=? AND (m.task_id=j.task_id OR EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=j.task_id AND i.parent_task_id=m.task_id)) AND m.project_id=j.project_id AND m.sender=? AND m.recipient=? AND m.role='root' AND m.room_id=?`, f.assignment, f.trigger, task, project, a.ID, root, a.ID, directRoom(root, a.ID)).Scan(&valid)
		if err != nil {
			return nil, err
		}
		if valid != 1 {
			assignmentTask := task
			var parentTask string
			if e := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, task).Scan(&parentTask); e == nil {
				assignmentTask = parentTask
			} else if !errors.Is(e, sql.ErrNoRows) {
				return nil, e
			}
			id, ok, e := operatorAssignmentSource(tx, assignmentTask, project, a.ID, f.trigger)
			if e != nil {
				return nil, e
			}
			if !ok && applyingID != "" {
				id, ok, e = operatorAssignmentSource(tx, assignmentTask, project, a.ID, applyingID)
				if e != nil {
					return nil, e
				}
			}
			if !ok || id != f.assignment {
				backlogWake, e = backlogFollowupAssignmentCurrent(tx, a, project, task, source[0], applyingID, f)
				if e != nil {
					return nil, e
				}
				if !backlogWake {
					return nil, fmt.Errorf("%w: follow-up assignment unavailable", errWorkflow)
				}
			}
		}
		if f.note != "" {
			err = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=? AND task_id=? AND project_id=? AND sender=? AND recipient=? AND role='operator' AND room_id=?`, f.note, task, project, operator, a.ID, directRoom(operator, a.ID)).Scan(&valid)
			if err != nil {
				return nil, err
			}
			if valid != 1 {
				command, _, fast, e := validFastHandoff(tx, f.note, task, project, a.ID, applyingID)
				if e != nil {
					return nil, e
				}
				if !fast {
					return nil, fmt.Errorf("%w: follow-up operator instruction unavailable", errWorkflow)
				}
				fastCommand, fastSource = command, f.note
				query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (?,(SELECT prior_origin_id FROM root_fast_handoffs WHERE source_id=?))`
				args = append(args, command, f.note)
			}
		}
		var heldNote string
		err = tx.QueryRow(`SELECT COALESCE(note_id,'') FROM task_holds WHERE job_id=? AND task_id=? AND po_id=? AND status='resolved'`, f.trigger, task, a.ID).Scan(&heldNote)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if heldNote != "" {
			err = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=? AND task_id=? AND project_id=? AND sender=? AND recipient=? AND role='operator' AND room_id=?`, heldNote, task, project, operator, a.ID, directRoom(operator, a.ID)).Scan(&valid)
			if err != nil {
				return nil, err
			}
			if valid != 1 {
				return nil, fmt.Errorf("%w: held instruction unavailable", errWorkflow)
			}
			query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id=?`
			args = append(args, heldNote)
		}
		if f.review != "" {
			if _, err := activeReviewWorker(tx, job{Task: task, Project: project, Kind: "review", Source: f.review}, a.ID); err != nil {
				return nil, err
			}
		}
		// A verified backlog wake has a planner or parent follow-up trigger,
		// not a task-bound legacy review or its continuation notes.
		if !backlogWake {
			oldNotes, notesOK, err := legacyReviewNotes(tx, f.trigger, task, project, a.ID)
			if err != nil {
				return nil, err
			}
			if !notesOK {
				return nil, fmt.Errorf("%w: earlier continuation instructions unavailable", errWorkflow)
			}
			if len(oldNotes) > 0 {
				query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (` + strings.TrimRight(strings.Repeat("?,", len(oldNotes)), ",") + `)`
				for _, id := range oldNotes {
					args = append(args, id)
				}
			}
		}
		// Carry authenticated parent-task decisions into a child review without widening rooms.
		query += ` UNION SELECT * FROM (SELECT ` + privateColumns + ` FROM messages WHERE id IN (SELECT f.note_id FROM po_followups f JOIN jobs j ON j.source_id=f.source_id JOIN po_work_items i ON i.parent_task_id=j.task_id WHERE i.child_task_id=? AND j.project_id=? AND j.agent_id=? AND f.note_id IS NOT NULL) AND sender=? AND recipient=? AND role='operator' AND room_id=? ORDER BY seq DESC LIMIT 12)`
		args = append(args, task, project, a.ID, operator, a.ID, directRoom(operator, a.ID))
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (SELECT note_id FROM root_hold_decisions WHERE task_id=?) AND sender=? AND recipient=? AND role='root' AND room_id=?`
		args = append(args, task, root, a.ID, directRoom(root, a.ID))
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (
			SELECT r.po_output_id FROM root_hold_evidence_assessments r
			JOIN task_holds h ON h.job_id=r.hold_job_id
			JOIN po_followups follow ON follow.trigger_id=h.job_id AND follow.source_id=?
			WHERE h.task_id=? AND h.project_id=? AND h.po_id=? AND h.status='resolved')
			AND sender=? AND recipient=? AND role='root' AND room_id=?`
		args = append(args, source[0], task, project, a.ID, root, a.ID, directRoom(root, a.ID))
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (?,?,?)`
		args = append(args, f.assignment, f.note, f.review)
	}
	if a.Role == "po" && task != "" && project == a.Project && kind != "po_hold_investigation" && kind != "po_uncertain_evidence" {
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (SELECT i.assessment_id FROM local_hold_investigations i JOIN task_holds h ON h.job_id=i.hold_job_id WHERE h.task_id=? AND h.project_id=? AND h.po_id=? AND i.assessment_id IS NOT NULL) AND project_id=? AND task_id=? AND sender=? AND recipient=? AND role='po'`
		args = append(args, task, project, a.ID, project, task, a.ID, a.ID)
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (SELECT e.assessment_id FROM uncertain_evidence_reviews e JOIN jobs w ON w.id=e.work_job_id AND w.task_id=e.child_task_id AND w.status='uncertain' JOIN projects p ON p.id=w.project_id AND p.po_id=e.po_id WHERE e.parent_task_id=? AND w.project_id=? AND e.po_id=? AND e.assessment_id IS NOT NULL) AND project_id=? AND task_id=? AND sender=? AND recipient=? AND role='po'`
		args = append(args, task, project, a.ID, project, task, a.ID, a.ID)
	}
	if pinLatestReceipt && a.Role == "po" && task != "" && project == a.Project {
		// Only the latest successful worker receipt addressed to this PO on the
		// exact task. Explicitly pinned review inputs always take precedence.
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id FROM messages m JOIN agents w ON w.id=m.sender AND w.role='worker' AND w.project_id=m.project_id WHERE m.task_id=? AND m.project_id=? AND m.recipient=? AND m.role='worker' AND m.room_id='dm:'||CASE WHEN m.sender<m.recipient THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END AND EXISTS(SELECT 1 FROM jobs review JOIN jobs work ON work.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=m.task_id AND latest.project_id=m.project_id AND latest.kind='work' ORDER BY latest.rowid DESC LIMIT 1) WHERE review.source_id=m.id AND review.task_id=m.task_id AND review.project_id=m.project_id AND review.agent_id=m.recipient AND review.kind='review' AND review.rowid>work.rowid AND work.agent_id=m.sender AND work.status='completed' AND COALESCE(work.diagnostic,'')='') ORDER BY m.seq DESC LIMIT 1)`
		args = append(args, task, project, a.ID)
	}
	if a.Role == "po" && task != "" && project == a.Project && (kind == "assignment" || kind == "po_continue" || kind == "po_followup" || kind == "approval_approved") {
		// Direct-child receipts are private to this PO. Pin only completed,
		// reviewed deliveries so their exact immutable attachment IDs can be
		// nominated as evidence for a later operator decision.
		query += ` UNION SELECT * FROM (SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id FROM messages m JOIN po_work_items i ON i.child_task_id=m.task_id JOIN tasks child ON child.id=i.child_task_id AND child.project_id=m.project_id AND child.status='completed' JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=m.project_id JOIN projects p ON p.id=parent.project_id AND p.po_id=parent.owner_id JOIN agents w ON w.id=m.sender AND w.role='worker' AND w.project_id=m.project_id WHERE i.parent_task_id=? AND m.project_id=? AND m.recipient=? AND p.po_id=? AND child.owner_id=p.po_id AND m.role='worker' AND EXISTS(SELECT 1 FROM jobs review JOIN jobs work ON work.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=child.id AND latest.project_id=m.project_id AND latest.kind='work' ORDER BY latest.rowid DESC LIMIT 1) WHERE review.source_id=m.id AND review.task_id=child.id AND review.project_id=m.project_id AND review.agent_id=p.po_id AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')='' AND review.rowid>work.rowid AND work.agent_id=w.id AND work.status='completed' AND COALESCE(work.diagnostic,'')='' AND EXISTS(SELECT 1 FROM messages input WHERE input.id=work.source_id AND input.task_id=child.id AND input.project_id=m.project_id AND m.seq>input.seq)) AND (SELECT count(*) FROM jobs x WHERE x.task_id=child.id AND x.kind='work')=1 AND (SELECT count(*) FROM messages x WHERE x.task_id=child.id AND x.project_id=m.project_id AND x.sender=w.id AND x.recipient=p.po_id AND x.role='worker')=1 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (parent.id,child.id)) OR (r.kind='agent' AND r.id IN (w.id,p.po_id))) ORDER BY m.seq DESC LIMIT 24)`
		args = append(args, task, project, a.ID, a.ID)
	}
	if a.Role == "po" && task != "" && project == a.Project && kind == "po_followup" {
		query += acceptedChildReportContextQuery
		args = append(args, a.ID, directRoom(a.ID, a.ID), task, project, applyingID)
	}
	if kind == "operator_message" && len(source) == 1 && parent != "" {
		// Root's operator DM can contain project-linked escalations alongside
		// general messages. Worker and PO threads retain exact project scope.
		query += ` UNION SELECT ` + privateColumns + ` FROM messages WHERE id IN (WITH RECURSIVE thread(id,depth) AS (SELECT m.id,1 FROM message_replies r JOIN messages child ON child.id=r.message_id JOIN messages m ON m.id=r.parent_id WHERE r.message_id=? AND child.room_id=? AND m.room_id=? AND (?=1 OR (COALESCE(child.project_id,'')=? AND COALESCE(m.project_id,'')=?)) UNION ALL SELECT m.id,thread.depth+1 FROM thread JOIN message_replies r ON r.message_id=thread.id JOIN messages m ON m.id=r.parent_id WHERE thread.depth<8 AND m.room_id=? AND (?=1 OR COALESCE(m.project_id,'')=?)) SELECT id FROM thread)`
		room := directRoom(operator, a.ID)
		rootDM := 0
		if a.ID == root {
			rootDM = 1
		}
		args = append(args, source[0], room, room, rootDM, project, project, room, rootDM, project)
	}
	if parent != "" {
		query += ` UNION SELECT id,sender,role,text,seq,CASE WHEN recipient=? AND project_id=? THEN recipient ELSE '' END,recipient,room_id
			FROM messages WHERE id=?`
		args = append(args, groupRecipient, project, parent)
	}
	query = "SELECT id,sender,role,text,group_recipient FROM (" + query + ") WHERE ((room_id LIKE 'dm:%' AND (sender=? OR recipient=?)) OR (room_id=? AND ?=1) OR (id=? AND ?<>'') OR (id=(SELECT prior_origin_id FROM root_fast_handoffs WHERE source_id=?) AND ?<>''))"
	groupAllowed := 0
	if project != "" && (a.Role == "root" || a.Project == project) {
		groupAllowed = 1
	}
	args = append(args, a.ID, a.ID, groupRecipient, groupAllowed, fastCommand, fastCommand, fastSource, fastSource)
	if kind == "operator_message" {
		if a.ID == root && project == "" {
			query += " AND (room_id=? OR (id IN (SELECT message_id FROM po_progress_notes) AND recipient=?))"
			args = append(args, directRoom(a.ID, operator), root)
		} else {
			query += " AND room_id=?"
			args = append(args, directRoom(a.ID, operator))
		}
	} else if kind == groupMessageKind {
		query += " AND room_id=?"
		args = append(args, groupRecipient)
	}
	query += " ORDER BY seq"
	messages, err := querySlice(tx, query, func(rows *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := rows.Scan(&m.ID, &m.Sender, &m.Role, &m.Text, &m.GroupRecipient)
		return m, err
	}, args...)
	if err != nil {
		return nil, err
	}
	for i := range messages {
		messages[i].Attachments, err = querySlice(tx,
			`SELECT a.id,a.name,a.media_type FROM message_attachments m
			JOIN attachments a ON a.id=m.attachment_id WHERE m.message_id=? ORDER BY a.id`,
			func(rows *sql.Rows) (runtimeapi.AttachmentRef, error) {
				var ref runtimeapi.AttachmentRef
				err := rows.Scan(&ref.ID, &ref.Name, &ref.MediaType)
				ref.Path = filepath.Join(s.dir, "attachments", ref.ID)
				return ref, err
			}, messages[i].ID)
		if err != nil {
			return nil, err
		}
	}
	if a.Role == "po" && task != "" && project == a.Project && kind == "po_followup" {
		if err := deduplicateAcceptedChildAttachments(tx, a.ID, task, project, applyingID, messages); err != nil {
			return nil, err
		}
	}
	if a.Role == "po" {
		if err := pinPOAttachmentText(tx, messages); err != nil {
			return nil, err
		}
	}
	return messages, nil
}

func (s *Service) complete(j job, result runtimeapi.Result, uploads []runtimeapi.Attachment, files []attachmentData, invalid error) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if invalid == nil && j.Request.LocalHoldSupervisor && len(result.Actions) == 1 && result.Actions[0].Type == "request_approval" && len(result.Attachments) == 0 && len(uploads) == 0 && len(files) == 0 {
		result.Text = ""
	}
	if j.Kind == "po_review_batch" && invalid != nil {
		var noLaunch interface{ PermanentNoLaunch() bool }
		if errors.As(invalid, &noLaunch) && noLaunch.PermanentNoLaunch() {
			return s.releaseUnstartedReviewBatch(j, invalid)
		}
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	err = s.write(func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRow("SELECT status FROM jobs WHERE id=?", j.ID).Scan(&state); err != nil {
			return err
		}
		if state == "completed" {
			return nil
		}
		if state != "submitted" && state != "running" {
			return fmt.Errorf("%w: result for %s job", errConflict, state)
		}
		if plan := j.Request.BacklogPlan; j.Kind == "po_backlog_plan" && plan != nil {
			var directionChanged *standingDirectionChanged
			errors.As(invalid, &directionChanged)
			current, err := standingBacklogDirectionContext(tx, plan.SnapshotID)
			if err != nil {
				return err
			}
			if current != plan.StandingGuidance || directionChanged != nil {
				return s.replaceStandingDirectionPlan(tx, j, current, payload)
			}
		}
		if invalid == nil {
			current, err := s.uploadAttachments(tx, j, result)
			if errors.Is(err, errWorkflow) {
				invalid = err
			} else if err != nil {
				return err
			}
			if invalid == nil && !slices.Equal(uploads, current) {
				invalid = fmt.Errorf("%w: attachment source changed before result commit", errWorkflow)
			}
		}
		diagnostic := ""
		applyRolledBack := false
		if invalid == nil {
			if _, err := tx.Exec("SAVEPOINT apply_result"); err != nil {
				return err
			}
			invalid = s.applyResult(tx, j, result, files)
			if invalid == nil {
				invalid = s.scheduleSnapshotStaffingAfterHire(tx, j, result.Actions)
			}
			if invalid != nil && !errors.Is(invalid, errWorkflow) {
				return invalid
			}
			if invalid != nil {
				if _, err := tx.Exec("ROLLBACK TO apply_result"); err != nil {
					return err
				}
				applyRolledBack = true
			}
			if _, err := tx.Exec("RELEASE apply_result"); err != nil {
				return err
			}
		}
		if runtimeapi.IsPlanRowDecisionJob(j.Kind) {
			if j.Kind == runtimeapi.PlanRowDecisionKind {
				if err := finishPlanRowReview(tx, j.ID); err != nil {
					return err
				}
			}
			if invalid != nil {
				diagnostic = invalid.Error()
			}
			if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, nullIfEmpty(diagnostic), j.ID); err != nil {
				return err
			}
			if invalid != nil || j.Kind == runtimeapi.PlanRowDecisionKind && len(result.Actions) == 0 {
				text := "The project owner found no supported operator question for this plan row. The row stayed blocked."
				if invalid != nil {
					text = "The plan row assessment could not apply a result. It did not dispatch work or change the row."
				}
				if err := operatorRootNotice(tx, j.Project, j.Request.TaskID, text); err != nil {
					return err
				}
			}
			return s.reconcileAfterCompletion(tx, j.Project)
		}
		if j.Kind == runtimeapi.LocalHoldDecisionReviewKind || j.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
			if invalid != nil {
				diagnostic = invalid.Error()
			}
			if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, nullIfEmpty(diagnostic), j.ID); err != nil {
				return err
			}
			if j.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
				if invalid == nil {
					if err := s.wakeAssessedProductPlanning(tx, j); err != nil {
						return err
					}
					if err := s.wakeIndependentAfterProductAssessment(tx, j); err != nil {
						return err
					}
				}
				if invalid != nil {
					text, err := rootHoldAssessmentNotice(tx, j.ID,
						"The project owner's answer assessment could not apply a result. Your recorded answer remains available and the assessment did not change the hold.",
						"The hold assessment could not apply a result. The assessment did not change the hold.")
					if err != nil {
						return err
					}
					if err := operatorRootNotice(tx, j.Project, j.Task, text); err != nil {
						return err
					}
				}
			} else if invalid != nil || len(result.Actions) == 0 {
				text := "Root finished reviewing the held task and raised no operator question. The hold was unchanged by this review."
				if invalid != nil {
					text = "Root's decision review could not apply a result. It raised no operator question and left the hold unchanged."
				}
				if err := operatorRootNotice(tx, j.Project, j.Task, text); err != nil {
					return err
				}
			}
			return s.reconcileAfterCompletion(tx, j.Project)
		}
		if invalid != nil {
			diagnostic = invalid.Error()
			if _, _, bound, err := supplementalReofferBinding(tx, j); err != nil {
				return err
			} else if bound {
				if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, diagnostic, j.ID); err != nil {
					return err
				}
				if err := operatorRootNotice(tx, j.Project, j.Task, "The evidence-based scheduling turn returned an invalid result. The deferred row and existing assignments are preserved."); err != nil {
					return err
				}
				return s.reconcileAfterCompletion(tx, j.Project)
			}

			if j.Kind == runtimeapi.SnapshotStaffingKind {
				bound, err := snapshotStaffingJobBound(tx, j.ID)
				if err != nil {
					return err
				}
				if bound {
					if err := workflowNotice(tx, j.Project, "snapshot-staffing-ended:"+j.ID, "The staffing result was rejected. No proposed reassignment was applied. Independently eligible work from the saved backlog can continue."); err != nil {
						return err
					}
					if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
						return err
					}
					return s.reconcileAfterCompletion(tx, j.Project)
				}
			}
			if j.Kind == "po_followup" {
				bound, err := backlogTransferAssessmentBound(tx, j.Source)
				if err != nil {
					return err
				}
				if bound {
					outcome, err := s.snapshotFollowupEnded(tx, j.Task, j.ID)
					if err != nil {
						return err
					}
					if outcome == snapshotContinue {
						if err := workflowNotice(tx, j.Project, "backlog-transfer-assessment-ended:"+j.ID,
							"The bounded work transfer result was rejected. No proposed transfer was applied. Independently eligible work from the saved backlog can continue."); err != nil {
							return err
						}
					} else if outcome == snapshotEscalate {
						// The final snapshot follow-up ended with nothing left under the parent.
						po, err := getAgent(tx, j.Agent)
						if err != nil {
							return err
						}
						if err := s.escalateExhaustedSnapshot(tx, j, po, "assigned", "The project owner did not choose a next task action after two follow-up turns. The task needs a decision; no further work was dispatched by the service."); err != nil {
							return err
						}
					}
					if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
						return err
					}
					return s.reconcileAfterCompletion(tx, j.Project)
				}
			}
			var independent int
			if err := tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes WHERE wake_source_id=?`, j.Source).Scan(&independent); err != nil {
				return err
			}
			if independent == 1 {
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, j.Project)
			}
			var attachmentCorrection int
			if j.Kind == "po_followup" {
				if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_parent_attachment_corrections WHERE source_id=? AND task_id=?)+(SELECT count(*) FROM po_parent_attachment_second_corrections WHERE source_id=? AND task_id=?)`, j.Source, j.Task, j.Source, j.Task).Scan(&attachmentCorrection); err != nil {
					return err
				}
			}
			if attachmentCorrection == 1 {
				if err := addMessage(tx, newID(), "service", j.Agent, "system", "The selected-feedback correction could not be applied; no actions from that result were committed. Review its diagnostic before further action.", j.Project, j.Task); err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, j.Project)
			}
			var requestErr *coordinationRequestError
			if j.Kind == "root_coordination" || j.Kind == "po_coordination" || errors.As(invalid, &requestErr) {
				var po string
				if requestErr != nil {
					po = j.Agent
				} else if err := tx.QueryRow(`SELECT po_id FROM po_coordination_requests WHERE source_id=? OR response_id=?`, j.Source, j.Source).Scan(&po); err != nil {
					return err
				}
				if err := addMessage(tx, newID(), "service", po, "system", "The coordination result could not be applied; no actions from that result were committed. Review the job diagnostic before requesting a new decision.", j.Project, j.Task); err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
					return err
				}
				return s.reconcileCoordinationWakes(tx, j.Project)
			}
			if j.Kind == "po_evidence" {
				if err := rejectPOEvidence(tx, j); err != nil {
					return err
				}
			}
		}
		if errors.Is(invalid, errStalledReceiptCorrectionMissing) || errors.Is(invalid, errStalledReceiptCorrectionRepeated) {
			return s.settleMissingStalledReceiptCorrection(tx, j, payload, diagnostic, errors.Is(invalid, errStalledReceiptCorrectionMissing))
		}
		if errors.Is(invalid, errStalledRevisionUnavailable) {
			if err := addMessage(tx, newID(), "service", j.Agent, "system",
				"The requested correction could not be assigned to the original worker with the original authorized inputs. The submission remains unaccepted. Resolve the worker route or input before asking for this correction again.",
				j.Project, j.Task); err != nil {
				return err
			}
			return s.parkRecoveredSliceReview(tx, j, payload, diagnostic)
		}
		if errors.Is(invalid, errStalledReceiptScopeChanged) {
			if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
				return err
			}
			return s.reconcileAfterCompletion(tx, j.Project)
		}
		if invalid != nil && j.Kind == "review" {
			receipt, err := stalledReviewReceiptSource(tx, j)
			if err != nil {
				return err
			}
			if receipt != j.Source || errors.Is(invalid, errStalledReceiptDeferred) {
				return s.parkRecoveredSliceReview(tx, j, payload, diagnostic)
			}
		}
		if invalid != nil {
			handled, err := s.handleEmptyProductionCorrection(tx, j, invalid, payload, applyRolledBack)
			if handled || err != nil {
				return err
			}
		}
		if invalid != nil && j.Request.Role == "po" && (j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup") {
			handled, err := s.handlePlanRetirementGrouping(tx, j, invalid, result, applyRolledBack && len(files) == 0 && len(uploads) == 0 && len(result.Attachments) == 0)
			if err != nil {
				return err
			}
			if handled {
				if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
					return err
				}
				current, err := groupingOutcomeCurrent(tx, j)
				if err != nil || !current {
					return err
				}
				if err := s.recordIndependentParentSource(tx, j.ID); err != nil {
					return err
				}
				if err := s.reconcileAfterCompletion(tx, j.Project); err != nil {
					return err
				}
				if applyRolledBack {
					return s.wakeRootAfterPlanRetirementGrouping(tx, j, invalid, result)
				}
				return nil
			}
		}
		var incompleteReceipt *incompleteReceiptCorrection
		var staleReceipt *staleReceiptCorrection
		var staleCustody *staleCustodyContinuation
		outcomeBound, err := independentOutcomeBound(tx, j.Source)
		if err != nil {
			return err
		}
		if invalid != nil && (outcomeBound || j.Request.IndependentParentOutcome) {
			message := fmt.Sprintf("Independent parent planning job %s returned a result the app could not apply. No proposed dispatch was committed. The job diagnostic and delivered events remain recorded.", j.ID)
			if err := workflowNotice(tx, j.Project, "independent-outcome-rejected:"+j.ID, message); err != nil {
				return err
			}
		}
		retriedIncompleteReceipt := false
		if errors.As(invalid, &incompleteReceipt) && len(files) == 0 && len(uploads) == 0 {
			var err error
			retriedIncompleteReceipt, err = s.retryIncompleteReceipt(tx, j, result, false)
			if err != nil {
				return err
			}
		}
		if invalid != nil && j.Kind == runtimeapi.ProjectReportDecisionAssessmentKind {
			if _, err := tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, invalid.Error(), j.ID); err != nil {
				return err
			}
			return operatorRootNotice(tx, j.Project, j.Task, "Your decision was recorded. The project owner's assessment did not return a usable next step.")
		}
		if invalid != nil && !outcomeBound && !j.Request.IndependentParentOutcome && !retriedIncompleteReceipt && !errors.As(invalid, &staleReceipt) && !errors.As(invalid, &staleCustody) && j.Kind != "project_report" && j.Kind != projectReportRecovery {
			var reviewErr *reviewConflictError
			var childPlanningErr *childPlanningConflictError
			if (errors.As(invalid, &reviewErr) || errors.As(invalid, &childPlanningErr)) && len(files) == 0 && len(uploads) == 0 {
				ok, err := reviewCorrectionEligible(tx, j)
				if err != nil {
					return err
				}
				if ok {
					a, err := getAgent(tx, j.Agent)
					if err != nil {
						return err
					}
					if err := s.poFollowThrough(tx, j, a, runtimeapi.Result{}, invalid.Error()); err != nil {
						return err
					}
					_, err = tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, invalid.Error(), j.ID)
					return err
				}
			}
			snapshotStalled := false
			var planning *workItemPlanningError
			if errors.As(invalid, &planning) && len(files) == 0 && len(uploads) == 0 {
				a, err := getAgent(tx, j.Agent)
				if err != nil {
					return err
				}
				if a.Role == "po" && (j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup" || (j.Kind == "approval_approved" && errors.Is(invalid, invalidWorkItemRouting))) && parentTaskOwned(tx, j, a) == nil {
					var other int
					if err = tx.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE task_id=? AND id<>? AND status IN ('pending','submitted','running','uncertain') AND NOT EXISTS(SELECT 1 FROM scope_draft_confirmations c WHERE c.task_id=jobs.task_id AND c.review_job_id=jobs.id AND jobs.status='uncertain'))+(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')`, j.Task, j.ID, j.Task).Scan(&other); err != nil {
						return err
					}
					saved, err := acceptedBacklogFollowupCurrent(tx, j, a)
					if err != nil {
						return err
					}
					if saved && other != 0 {
						outcome, err := s.snapshotFollowupEnded(tx, j.Task, j.ID)
						if err != nil {
							return err
						}
						// An exhausted parent takes the pre-saved-backlog blocked path below.
						snapshotStalled = outcome == snapshotEscalate
						saved = !snapshotStalled
					}
					if other == 0 || saved {
						if err = s.poFollowThrough(tx, j, a, runtimeapi.Result{}, planning.Error()); err != nil {
							return err
						}
						if j.Kind == "assignment" {
							if _, err = tx.Exec(`INSERT INTO po_assignment_corrections(source_id) SELECT source_id FROM po_followups WHERE trigger_id=? AND assignment_id=? ON CONFLICT DO NOTHING`, j.ID, j.Source); err != nil {
								return err
							}
						}
						_, err = tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, invalid.Error(), j.ID)
						if err == nil && saved {
							return s.reconcileAfterCompletion(tx, j.Project)
						}
						return err
					}
				}
			}
			if applyRolledBack && !snapshotStalled && j.Kind == "po_followup" && j.Request.Role == "po" && len(files) == 0 && len(uploads) == 0 {
				po, err := getAgent(tx, j.Agent)
				if err != nil {
					return err
				}
				saved, err := acceptedBacklogFollowupCurrent(tx, j, po)
				if err != nil {
					return err
				}
				outcome := snapshotContinue
				if saved {
					if outcome, err = s.snapshotFollowupEnded(tx, j.Task, j.ID); err != nil {
						return err
					}
					if outcome == snapshotContinue {
						if err := workflowNotice(tx, j.Project, "backlog-followup-ended:"+j.ID,
							"The follow-up result was rejected and no proposed actions were applied. Independently eligible work from the saved backlog can continue."); err != nil {
							return err
						}
					}
				}
				// An exhausted parent takes the pre-saved-backlog blocked path below.
				if saved && outcome != snapshotEscalate {
					if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
						return err
					}
					return s.reconcileAfterCompletion(tx, j.Project)
				}
				snapshotStalled = outcome == snapshotEscalate
			}
			if applyRolledBack && j.Kind == "approval_approved" && j.Request.Role == "po" && diagnostic == rejectedBacklogFollowup {
				current, err := savedBacklogSurvivesRejectedApproval(tx, j)
				if err != nil {
					return err
				}
				if current {
					if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, diagnostic, j.ID); err != nil {
						return err
					}
					if err := workflowNotice(tx, j.Project, "backlog-decision-rejected:"+j.ID,
						"The project owner could not apply the approval response to the saved plan. The decision remains recorded and no proposed work was applied. Independently eligible saved work can continue."); err != nil {
						return err
					}
					return s.reconcileAfterCompletion(tx, j.Project)
				}
			}
			if j.Task != "" && j.Kind != "po_hold_investigation" {
				text, err := blockedNoticeText(tx, j.Task)
				if err != nil {
					return err
				}
				if err := workflowNotice(tx, j.Project, "blocked:"+j.ID, text); err != nil {
					return err
				}
			}
			if j.Kind == "po_hold_investigation" {
				if err := recordHoldInvestigationStopped(tx, j.Project, j.ID, j.Source); err != nil {
					return err
				}
			}
			if j.Task != "" && j.Kind != "po_hold_investigation" {
				if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=? AND status!='completed'", j.Task); err != nil {
					return err
				}
				if err := s.maybeFollowParent(tx, j); err != nil {
					return err
				}
			}
			if snapshotStalled {
				if err := s.wakeRootForExhaustedSnapshot(tx, j); err != nil {
					return err
				}
			}
			internalWake := 0
			if j.Kind == "root_backlog" || j.Kind == "po_hold_investigation" {
				internalWake = 1
			}
			if j.Kind == "task_blocked" && j.Agent == root {
				if err := tx.QueryRow(`SELECT count(*) FROM task_internal_wakes WHERE source_id=?`, j.Source).Scan(&internalWake); err != nil {
					return err
				}
			}
			if internalWake == 0 && j.Task != "" {
				if err := tx.QueryRow(`SELECT count(*) FROM task_local_supervisions WHERE recovery_task_id=?`, j.Task).Scan(&internalWake); err != nil {
					return err
				}
			}
			if j.Kind != groupMessageKind && internalWake == 0 {
				visible, err := s.wakeRootForInvalidParentResult(tx, j, diagnostic)
				if err == nil && !visible {
					visible, err = explainInvalidRootResult(tx, j, diagnostic)
				}
				if err != nil {
					return err
				}
				if !visible {
					if err := addMessage(tx, newID(), "service", operator, "system", diagnostic, j.Project, j.Task); err != nil {
						return err
					}
				}
			}
		}
		if invalid == nil {
			if err := recordHoldSupervisionNoAction(tx, j, result); err != nil {
				return err
			}
			if err := recordTechnicalHoldKept(tx, j, result); err != nil {
				return err
			}
		}
		_, err = tx.Exec("UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?", payload, nullIfEmpty(diagnostic), j.ID)
		if err != nil || j.Project == "" {
			return err
		}
		if invalid != nil {
			if j.Kind == runtimeapi.AcceptedReportFeedbackKind && applyRolledBack && diagnostic == acceptedFeedbackReferenceDiagnostic {
				corrected, err := s.correctRejectedFeedbackReferences(tx, j.ID)
				if err != nil {
					return err
				}
				if corrected {
					return s.reconcileAfterCompletion(tx, j.Project)
				}
			}
			if runtimeapi.IsAcceptedReportFeedback(j.Kind) {
				if err = operatorRootNotice(tx, j.Project, "", "The project owner could not complete the accepted report feedback review. The evidence or result is unavailable."); err != nil {
					return err
				}
			}
			if j.Kind == runtimeapi.RootWorkerQuestionKind {
				if err = endProductQuestionRelay(tx, j.ID, false); err != nil {
					return err
				}
			}
			if err = recordRepeatedOversizedRootDecision(tx, j, result, diagnostic); err != nil {
				return err
			}
		}
		if invalid == nil {
			if err = s.maybeEnqueueAcceptedFeedback(tx, j, result.Actions); err != nil {
				return err
			}
			if err = deliverIsolatedIntakePreview(tx, j, result.Attachments); err != nil {
				return err
			}
			if err = s.publishAcceptedLocalCandidate(tx, j); err != nil {
				return err
			}
			if j.Kind == "review" && j.Request.IndependentReviewIsolation {
				candidate, err := localCandidateAcceptedReview(tx, j, true)
				if err != nil {
					return err
				}
				if candidate {
					settled := j
					settled.Status = "completed"
					if err = s.maybeFollowParent(tx, settled); err != nil {
						return err
					}
				}
			}
			if err = s.publishSupplementalCandidateReview(tx, j); err != nil {
				return err
			}
			if err = s.publishBacklogMilestone(tx, j, result.Actions); err != nil {
				return err
			}

		}
		if err = s.recordIndependentParentSource(tx, j.ID); err != nil {
			return err
		}
		if invalid != nil && j.Kind == "project_report" {
			if err := recordProjectReportIssue(tx, j.ID); err != nil {
				return err
			}
		}
		return s.reconcileAfterCompletion(tx, j.Project)
	})
	if err == nil {
		s.cancelStoppedRuns()
		s.signal()
	}
	return err
}

// Preserve the job disposition when a separate project wake must be deferred.
func (s *Service) reconcileAfterCompletion(tx *sql.Tx, project string) error {
	if project == "" {
		return nil
	}
	if _, err := tx.Exec("SAVEPOINT local_supervision"); err != nil {
		return err
	}
	if wakeErr := s.reconcileProjectWakes(tx, project); wakeErr != nil {
		if _, err := tx.Exec("ROLLBACK TO local_supervision"); err != nil {
			return err
		}
		log.Printf("local hold supervision deferred: %v", wakeErr)
	}
	_, err := tx.Exec("RELEASE local_supervision")
	return err
}

func (s *Service) applyResult(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if j.Kind == runtimeapi.FencedPODirectReceiptKind {
		a, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		return s.applyFencedPODirectReceipt(tx, a, j, result, files)
	}
	if j.Kind == "operator_message" && j.Task == "" && j.Request.Role == "po" && len(result.Attachments) == 0 && len(files) == 0 {
		var prior string
		err := tx.QueryRow(`SELECT reply.text FROM fenced_po_direct_receipts d JOIN messages reply ON reply.id=d.reply_id
	 WHERE d.original_job_id=? AND d.source_id=? AND reply.sender=? AND reply.recipient='operator'`, j.ID, j.Source, j.Agent).Scan(&prior)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && strings.TrimSpace(prior) == strings.TrimSpace(result.Text) {
			result.Text = ""
		}
	}
	if j.Kind == runtimeapi.ReceiptEvidenceReplyKind {

		return s.applyReceiptEvidenceReply(tx, j, result, files)
	}
	if j.Request.StalledReceiptDecision && j.Request.ReceiptRevision != nil &&
		len(result.Actions) == 0 && len(result.Attachments) == 0 && len(files) == 0 && strings.TrimSpace(result.Text) == "" {
		_, current, err := s.stalledRevisionAuthority(tx, j)
		if err != nil {
			return err
		}
		if !current {
			return errStalledReceiptScopeChanged
		}
		return errStalledReceiptCorrectionMissing
	}
	if slices.ContainsFunc(result.Actions, func(a runtimeapi.Action) bool { return a.Type == runtimeapi.RequestReceiptRevisionAction }) {
		return s.requestStalledReceiptRevision(tx, j, result, files)
	}
	if len(result.Actions) > 0 && result.Actions[0].Type == runtimeapi.RequestReceiptEvidenceAction {
		valid, err := s.validIndependentReview(tx, j)
		if err != nil {
			return err
		}
		if !valid {
			return workItemPlanning("the exact original isolated receipt is unavailable")
		}
		return s.requestReceiptEvidence(tx, j, result, files)
	}

	if offer := j.Request.RootExistingTask; offer != nil && offer.Confirmed {
		if len(result.Actions) > 1 || (len(result.Actions) == 1 && result.Actions[0].Type != "fast_delegate") || len(result.Attachments) != 0 || len(files) != 0 {
			return fmt.Errorf("%w: a confirmed existing assignment offers only its bounded continuation", errWorkflow)
		}
	}

	if offer := j.Request.RootExistingTask; offer != nil {
		for _, action := range result.Actions {
			if action.Type == "delegate" && action.Project == offer.ProjectID && strings.EqualFold(strings.TrimSpace(action.Title), strings.TrimSpace(offer.Title)) {
				return fmt.Errorf("%w: this request names an existing assignment; use the offered continuation", errWorkflow)
			}
		}
	}

	for index, action := range result.Actions {
		if action.Type == runtimeapi.RecordStandingGuidanceAction {
			if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 ||
				action.StandingGuidance == nil || !reflect.DeepEqual(action, runtimeapi.Action{
				Type: action.Type, Project: action.Project, StandingGuidance: action.StandingGuidance,
			}) {
				return errWorkflow
			}
		}
		if action.RetainedCheckout != nil && !(j.Request.Role == "po" && j.Request.RetainedCheckoutApproval && retainedCheckoutProposalTurn(j.Kind) && hasPOReportDecision(result) && index == 1) {
			return workItemPlanning("retained checkout authority is valid only on the exact project-owner report request")
		}
	}
	if j.Request.RetainedCheckoutWork && (len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0) {
		return workItemPlanning("retained checkout work may return a text receipt only")
	}

	if j.Kind == "review" {
		if err := validateRetainedCheckoutReview(tx, j, result, files); err != nil {
			return err
		}
	}

	if runtimeapi.IsAcceptedReportFeedback(j.Kind) {
		a, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		return s.applyAcceptedFeedback(tx, j, a, result, files)
	}
	if j.Request.LocalCandidateIntake {
		return s.applyLocalCandidateRoot(tx, j, result, files)
	}
	if len(j.Request.LocalCandidateReportIDs) != 0 || len(j.Request.LocalCandidateIssueKeys) != 0 {
		return s.applyLocalCandidateAssignment(tx, j, result, files)
	}
	if j.Request.LocalCandidateWork && len(result.Actions) != 0 {
		return workItemPlanning("a local candidate worker may return text and artifacts only")
	}
	if j.Kind == runtimeapi.ProjectReportDecisionAssessmentKind {
		return s.applyReportDecisionAssessment(tx, j, result, files)
	}
	if j.Request.Role == "po" && (j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup" || j.Kind == "approval_approved") {
		var err error
		j, result, err = extractPOReportDecision(tx, j, result)
		if err != nil {
			return err
		}
	}
	if j.Kind == runtimeapi.RootProductChoiceAnswerKind {
		return s.applyRootProductChoiceAnswer(tx, j, result, files)
	}
	if j.Request.BacklogMilestonePublication {
		if err := s.backlogMilestoneRequestCurrent(tx, j); err != nil {
			return err
		}
	}
	if j.Agent == root && j.Kind == "project_report" {
		if milestone, err := backlogMilestonePublication(tx, j.Source); err != nil {
			return err
		} else if milestone && (len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0) {
			return workItemPlanning("a backlog milestone relay may only summarize the chosen original receipt")
		}
		if err := validateReportDecision(j, result, files); err != nil {
			return err
		}
		if len(result.Actions) != 0 {
			var exists bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM project_report_decisions WHERE report_message_id=? UNION ALL SELECT 1 FROM project_report_choices WHERE report_message_id=?)", j.Source, j.Source).Scan(&exists); err != nil {
				return err
			}
			if exists {
				result.Actions = nil
			}
		}
	}
	if j.Agent == root && j.Kind == "operator_message" {
		var err error
		result, err = normalizeDetachedRootApproval(tx, j, result, files)
		if err != nil {
			return err
		}
		target, err := rootFileHandoffProject(tx, j.Source)
		if err != nil {
			return err
		}
		if target != "" && (len(files) != 0 || len(result.Attachments) != 0 || len(result.Actions) > 1 ||
			(len(result.Actions) == 1 && (result.Actions[0].Type != "handoff_evidence" || len(result.Actions[0].ReferenceIDs) == 0))) {
			return fmt.Errorf("%w: this operator upload permits only selected evidence forwarding", errWorkflow)
		}
	}

	for _, action := range result.Actions {
		if action.Type == runtimeapi.RequestProductChoiceAction {
			if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 {
				return workItemPlanning("a Root product choice must be a standalone informational action")
			}
			if j.Agent == root && j.Kind == "project_report" {
				return s.requestProjectReportChoice(tx, j, result.Text, action)
			}
			return s.requestRootProductChoice(tx, j, action)
		}
		if action.ProductChoice != nil && action.Type != runtimeapi.ProductQuestionAction {
			return workItemPlanning("choice options are only available on informational product questions")
		}
	}
	if err := validatePODecisionResult(tx, j, result, files); err != nil {
		return err
	}
	productionCorrection, current, err := emptyProductionCorrectionCurrent(tx, j)
	if err != nil {
		return err
	}
	if productionCorrection {
		if !current {
			return fmt.Errorf("%w: production correction authority changed", errWorkflow)
		}
		if len(result.Actions) == 0 {
			return fmt.Errorf("%w: the production correction did not choose a next action", errWorkflow)
		}
	}
	if len(result.Actions) == 1 && result.Actions[0].Type == "report" &&
		strings.TrimSpace(result.Actions[0].Body) != "" &&
		(result.Actions[0].Recipient == "" || result.Actions[0].Recipient == root) &&
		len(result.Attachments) == 0 && len(files) == 0 {
		eligible, err := emptyProductionReportOrigin(tx, j)
		if err != nil {
			return err
		}
		if eligible {
			return invalidEmptyProductionReport
		}
	}
	if err := ordinaryGroupingRejection(tx, j, result); err != nil {
		return err
	}
	for _, action := range result.Actions {
		if action.Type != "delegate_decision" {
			continue
		}
		if j.Agent != root || j.Kind != "operator_message" || j.Task != "" || j.Request.IsolatedOperatorIntake ||
			j.Request.CorrectionPreapplyReport || j.Request.LocalHoldSupervisor || len(result.Actions) != 1 ||
			len(files) != 0 || len(result.Attachments) != 0 || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" ||
			action.ReplanFromTask != "" || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 {
			return fmt.Errorf("%w: a decision-only delegation must be a standalone Root operator turn", errWorkflow)
		}
		if _, bound, err := readRootCleanHandoff(tx, j.Source); err != nil {
			return err
		} else if bound {
			return fmt.Errorf("%w: decision-only delegation is unavailable for a scoped workspace handoff", errWorkflow)
		}
	}

	if index := slices.IndexFunc(result.Actions, func(a runtimeapi.Action) bool { return a.Type == runtimeapi.ProductQuestionAction }); index >= 0 {
		question := result.Actions[index]
		ordinary := make([]runtimeapi.Action, 0, len(result.Actions)-1)
		for i, action := range result.Actions {
			if i == index {
				continue
			}
			if action.Type != "queue_work_item" && action.Type != "report_progress" {
				return workItemPlanning("a product question can accompany only ordinary independent planning and progress")
			}
			ordinary = append(ordinary, action)
		}
		if err := s.requestProductQuestion(tx, j, runtimeapi.Result{Actions: []runtimeapi.Action{question}, Attachments: result.Attachments}, files); err != nil {
			return err
		}
		if len(ordinary) == 0 {
			return nil
		}
		result.Actions = ordinary
	}

	if j.Request.ProjectApprovalAnswer {
		return s.assessProjectApprovalAnswer(tx, j, result, files)
	}

	if j.Kind == runtimeapi.SnapshotStaffingKind {
		return s.applySnapshotStaffing(tx, j, result, files)
	}
	if runtimeapi.WorkerQuestionConversation(j.Kind) {
		return s.applyWorkerQuestionConversation(tx, j, result, files)
	}
	if j.Request.Role == "po" && len(files) != 0 {
		return errPOWorkspaceAttachment
	}
	if _, err := validateRootCleanResult(tx, j, result, files); err != nil {
		return err
	}
	if j.Request.POApprovalDenialAck && len(result.Actions) != 0 {
		return fmt.Errorf("%w: PO denial acknowledgment cannot contain actions", errWorkflow)
	}
	if j.Request.IsolatedOperatorIntake {
		return s.applyIsolatedOperatorIntake(tx, j, result, files)
	}
	if j.Kind == runtimeapi.PlanRowDecisionKind {
		return applyPlanRowDecision(tx, j, result, files)
	}
	if j.Kind == runtimeapi.PlanRowAnswerKind {
		return s.applyPlanRowAnswer(tx, j, result, files)
	}
	if j.Kind == runtimeapi.LocalHoldDecisionReviewKind {
		return s.applyLocalHoldDecisionReview(tx, j, result, files)
	}
	if j.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
		return s.applyLocalHoldAnswerAssessment(tx, j, result, files)
	}
	if j.Request.LocalHoldSupervisor && len(result.Actions) == 1 && result.Actions[0].Type == "request_approval" && (len(result.Attachments) != 0 || len(files) != 0) {
		return fmt.Errorf("%w: local hold decision must be a standalone question", errWorkflow)
	}
	if j.Kind == "po_followup" {
		if err := validateAssessedProductPlanning(tx, j, result, files); err != nil {
			return err
		}
		current, err := replanParentWakeCurrent(tx, j)
		if err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("%w: reconsidered parent authority changed", errWorkflow)
		}
	}
	for _, action := range result.Actions {
		if action.Type == runtimeapi.FulfillSnapshotScopeAction {
			if len(result.Actions) != 1 || len(files) != 0 || len(result.Attachments) != 0 {
				return workItemPlanning("saved snapshot fulfillment must be the only action")
			}
			return s.fulfillSnapshotScope(tx, j, action)
		}
	}
	for _, a := range result.Actions {
		if (a.SavedSnapshotID != "" || a.SavedSnapshotRevision != "" || a.SavedSnapshotEvidence != "" || a.SavedSnapshotIdentity != "" || a.SavedSnapshotCriteria != "") &&
			(a.Type != "queue_work_item" || !j.Request.InitialProjectPlan || j.Request.IsolatedDirectAssignment || j.Request.IndependentParentOutcome) {
			return fmt.Errorf("%w: saved snapshot overlap requires ordinary tracked planning", errWorkflow)
		}
		if a.IndependentProductReportID != "" && (a.Type != "queue_work_item" || !runtimeapi.ProductQuestionAllowed(j.Request) || !clientID.MatchString(a.IndependentProductReportID)) {
			return workItemPlanning("a product independence attestation requires ordinary tracked planning and an exact report")
		}
		if a.TechnicalHold && (a.Type != "hold_task" || !j.Request.TechnicalHoldSelection || j.Request.Role != "po") {
			return fmt.Errorf("%w: technical hold classification unavailable", errWorkflow)
		}
		if a.ReplanFromTask != "" && (j.Agent != root || j.Kind != "operator_message" || a.Type != "delegate") {
			return fmt.Errorf("%w: a prior assignment may be selected only by an ordinary Root delegation", errWorkflow)
		}
		if a.PlanPredecessor != "" && a.Type != "retire_plan_row" && (a.Type != "queue_work_item" || !j.Request.InitialProjectPlan || j.Request.IsolatedDirectAssignment) {
			return fmt.Errorf("%w: a plan predecessor requires an ordinary project plan work item", errWorkflow)
		}
	}
	if j.Kind == "scope_review" || j.Kind == "scope_decision" {
		return fmt.Errorf("%w: legacy scope handoff is retired", errWorkflow)
	}
	if j.Kind == "assignment" {
		if bound, ok, err := validIsolatedDirectAssignment(tx, j); err != nil {
			return err
		} else if bound && !ok {
			return fmt.Errorf("%w: isolated assignment authority changed", errWorkflow)
		}
		if j.Request.IsolatedDirectAssignment {
			if len(result.Attachments) != 0 || len(files) != 0 {
				return fmt.Errorf("%w: isolated assignment cannot send attachments", errWorkflow)
			}
			for _, a := range result.Actions {
				if a.Type != "queue_work_item" && a.Type != "report_progress" {
					return fmt.Errorf("%w: isolated assignment permits only scoped work and progress", errWorkflow)
				}
			}
		}
		bound, ok, err := directRootAssignmentValid(tx, j)
		if err != nil {
			return err
		}
		if bound && !ok {
			return fmt.Errorf("%w: assignment authority changed", errWorkflow)
		}
	}
	if j.Kind == "po_backlog_plan" {
		if j.Request.BacklogPlan != nil && j.Request.BacklogPlan.PreparationOnly {
			return s.applyStalledBacklogPreparation(tx, j, result, files)
		}
		return s.applyBacklogPlan(tx, j, result, files)
	}
	if j.Kind == "po_followup" || j.Kind == "root_independent_backlog" {
		bound, ok, err := independentWakeValid(tx, j)
		if err != nil {
			return err
		}
		if bound && !ok {
			return fmt.Errorf("%w: independent wake authority changed", errWorkflow)
		}
	}
	parentAttachmentCorrection := false
	if j.Kind == "po_followup" {
		bound, ok, err := s.parentAttachmentCorrectionValid(tx, j)
		if err != nil {
			return err
		}
		if bound && !ok {
			return fmt.Errorf("%w: %w", errWorkflow, errParentAttachmentStale)
		}
		parentAttachmentCorrection = bound
		if bound {
			substantive := false
			for _, action := range result.Actions {
				if action.Type != "report_progress" {
					substantive = true
					break
				}
			}
			if substantive {
				res, err := tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=? AND project_id=? AND owner_id=? AND status='blocked'`, j.Task, j.Project, j.Agent)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n != 1 {
					return fmt.Errorf("%w: %w", errWorkflow, errParentAttachmentStale)
				}
			}
		}
	}
	if j.Request.FastHandoff {
		if len(result.Actions) > 1 || len(result.Attachments) != 0 || len(files) != 0 || (len(result.Actions) == 1 && result.Actions[0].Type != "queue_work_item") {
			return fmt.Errorf("%w: fast continuation permits at most one scoped work item", errWorkflow)
		}
		_, _, ok, err := validFastHandoff(tx, j.Source, j.Task, j.Project, j.Agent, j.ID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: fast continuation authority changed", errWorkflow)
		}
	}
	for _, target := range [][2]string{{"job", j.ID}, {"agent", j.Agent}, {"task", j.Task}} {
		if err := requireCurrentRow(tx, target[0], target[1]); err != nil {
			return err
		}
	}
	if j.Kind == "work" {
		var restricted int
		if err := tx.QueryRow(`SELECT count(*) FROM workspace_reuse_leases l JOIN po_work_items i ON i.child_task_id=? JOIN approvals a ON a.task_id=i.parent_task_id AND a.status='pending' WHERE l.job_id=?`, j.Task, j.ID).Scan(&restricted); err != nil {
			return err
		}
		if restricted != 0 {
			result.Actions = nil
		}
	}
	a, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	if a.Role != j.Request.Role || (a.Role != "root" && a.Project != j.Project) {
		return fmt.Errorf("%w: runtime owner scope changed", errWorkflow)
	}
	if j.Kind == "po_followup" {
		var snapshot bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshots b JOIN po_followups f
			ON f.source_id=? AND f.assignment_id=b.assignment_id AND f.phase='assigned' AND f.note_id IS NULL AND f.review_id IS NULL
			WHERE b.parent_id=? AND b.project_id=?)`, j.Source, j.Task, j.Project).Scan(&snapshot); err != nil {
			return err
		}
		if snapshot {
			current, err := acceptedBacklogFollowupCurrent(tx, j, a)
			if err != nil {
				return err
			}
			if !current {
				return fmt.Errorf("%w: saved backlog follow-up authority changed", errWorkflow)
			}
		}
		if bound, err := s.applyBacklogTransferAssessment(tx, j, a, result, files); bound || err != nil {
			return err
		}
		grouped, fresh, err := planRetirementGroupingCurrent(tx, j)
		if err != nil {
			return err
		}
		if grouped && !fresh {
			return fmt.Errorf("%w: planning correction authority changed", errWorkflow)
		}
		bound, current, err := planRetirementCorrectionCurrent(tx, j)
		if err != nil {
			return err
		}
		if bound != j.Request.PlanRetirementOnly || (bound && !current) {
			return fmt.Errorf("%w: retirement correction authority changed", errWorkflow)
		}
	}
	if j.Request.PlanRetirementOnly {
		return s.applyPlanRetirementCorrection(tx, j, a, result, files)
	}
	if j.Kind == "po_followup" || j.Request.IndependentParentOutcome {
		bound, current, err := s.validIndependentParentOutcome(tx, j)
		if err != nil {
			return err
		}
		if bound {
			if !current {
				return fmt.Errorf("%w: independent parent outcome authority changed", errWorkflow)
			}
			return s.applyIndependentParentOutcome(tx, j, a, result, files)
		}
	}
	if bound, current, err := s.currentCustodyContinuation(tx, j); err != nil {
		return err
	} else if bound && !current {
		return &staleCustodyContinuation{}
	}
	if bound, current, err := s.currentReceiptRetry(tx, j); err != nil {
		return err
	} else if bound && !current {
		return &staleReceiptCorrection{}
	}
	receiptSource, err := stalledReviewReceiptSource(tx, j)
	if err != nil {
		return err
	}
	recoveredSliceReview := receiptSource != j.Source

	var scopedDeferral bool
	if j.Kind == "review" && j.Request.IndependentReviewIsolation &&
		(recoveredSliceReview || (len(files) == 0 && stalledReceiptDeferral(j, result))) {
		bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: j.Task})
		if err != nil {
			return err
		}
		if bound && !current {
			return errStalledReceiptScopeChanged
		}
		scopedDeferral = bound && !recoveredSliceReview
	}
	var independentReview int
	if err := tx.QueryRow(`SELECT count(*) FROM independent_review_workspaces WHERE job_id=?`, j.ID).Scan(&independentReview); err != nil {
		return err
	}
	if independentReview != 0 || j.Request.IndependentReviewIsolation {
		valid, err := s.validIndependentReview(tx, j)
		if err != nil {
			return err
		}
		if !valid {
			if scopedDeferral || recoveredSliceReview {
				return errStalledReceiptScopeChanged
			}
			return fmt.Errorf("%w: independent review authority changed", errWorkflow)
		}
		for _, action := range result.Actions {
			if j.Request.BlockedParentReceiptReview && action.Type != "accept_result" && action.Type != "report" && action.Type != "report_progress" {
				return fmt.Errorf("%w: fenced parent review permits exact receipt acceptance or progress only", errWorkflow)
			}
			switch action.Type {
			case "accept_result", "report", "report_progress", "hold_task", "request_approval":
			default:
				return fmt.Errorf("%w: independent review permits receipt decisions only", errWorkflow)
			}
		}
	}
	if scopedDeferral {
		return errStalledReceiptDeferred
	}
	if recoveredSliceReview {
		if len(files) != 0 || len(result.Attachments) != 0 {
			return workItemPlanning("a recovered backlog review permits only the original receipt files")
		}
		for _, action := range result.Actions {
			if privateStalledReceiptReassessment(j.Request.Instructions) && (action.Recipient == root || action.Type == "report_progress") {
				return workItemPlanning("a receipt content reassessment is private")
			}
			switch action.Type {
			case "accept_result", "report", "report_progress":
			default:
				return workItemPlanning(recoveredStalledReviewUnsupportedAction)
			}
		}
	}
	if recoveredSliceReview {
		if len(result.Actions) == 0 || result.Actions[0].Type != "accept_result" {
			return workItemPlanning("the project owner did not accept the recovered backlog receipt")
		}
		if len(result.Actions) > 2 || len(result.Actions) == 2 && result.Actions[1].Type != "report" && result.Actions[1].Type != "report_progress" {
			return workItemPlanning("a recovered backlog review requires one acceptance and at most one report or progress action")
		}
	}
	var independentContinuation int
	if err := tx.QueryRow(`SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=?`, j.ID).Scan(&independentContinuation); err != nil {
		return err
	}
	if independentContinuation != 0 || j.Request.IndependentPOContinuationIsolation {
		valid, err := s.validIndependentPOContinuation(tx, j)
		if err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: independent continuation authority changed", errWorkflow)
		}
		for _, action := range result.Actions {
			if j.Kind == "po_hold_investigation" {
				return fmt.Errorf("%w: hold investigation requires text only", errWorkflow)
			}
			switch action.Type {
			case "accept_result", "report", "report_progress", "hold_task", "request_approval":
			default:
				return fmt.Errorf("%w: independent continuation permits receipt decisions only", errWorkflow)
			}
		}
	}
	if len(result.Text) > 128*1024 {
		return fmt.Errorf("%w: result exceeds limits", errWorkflow)
	}
	if err := validateBacklogIntakeResult(tx, j, result.Actions); err != nil {
		return err
	}
	core, childExtras, err := splitOrdinaryChildReview(tx, j, a, result.Actions)
	if err != nil {
		return err
	}
	result.Actions = core
	durablePlanRows := j.Request.InitialProjectPlan && (slices.ContainsFunc(result.Actions, isPlanWorkAction) || (j.Request.IsolatedDirectAssignment && slices.ContainsFunc(result.Actions, func(a runtimeapi.Action) bool { return a.Type == "queue_work_item" })))
	for _, action := range result.Actions {
		if durablePlanRows && isPlanLocalAction(action) {
			continue
		}
		if len(action.ReferenceIDs) != 0 && !(a.ID == root && action.Type == "handoff_evidence") && (a.Role != "po" || action.Type != "queue_work_item" || !j.Request.ReferenceSelection || j.Request.FastHandoff || j.Request.ReportOnly || j.Request.ChildReceiptOnly || j.Request.ChildHoldReview || j.Request.ParentHoldProgressReview || j.Request.POIntake || j.Request.LocalHoldSupervisor || len(j.Request.ReviewBatch) != 0 || j.Kind == "po_coordination") {
			return fmt.Errorf("%w: worker references unavailable in this turn", errWorkflow)
		}
		if action.Type == "fast_delegate" && (len(result.Actions) != 1 || len(files) != 0 || len(result.Attachments) != 0) {
			return fmt.Errorf("%w: fast continuation must be the only action", errWorkflow)
		}
		if a.Role == "po" && action.Type == "queue_work_item" && (action.Model != "" || action.Provider != "" || action.Effort != "") && (j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup" || j.Kind == "approval_approved") {
			// The runtime preserves routing fields on a work item for this
			// scoped rejection. Outside a durable plan, which blocks only the
			// affected row, the PO receives one planning correction instead
			// of a blocked parent; nothing in the result is applied.
			return invalidWorkItemRouting
		}
		if action.Effort != "" && (a.Role != "po" || (action.Type != "create_worker" && action.Type != "create_one_shot_worker")) {
			return fmt.Errorf("%w: reasoning effort is only available for new workers", errWorkflow)
		}
		if action.Provider != "" && (a.Role != "po" || (action.Type != "create_worker" && action.Type != "create_one_shot_worker")) {
			return fmt.Errorf("%w: provider is only available for new workers", errWorkflow)
		}
		if action.Model != "" && (a.Role != "po" || (action.Type != "create_worker" && action.Type != "create_one_shot_worker")) {
			return fmt.Errorf("%w: model is only available for new workers", errWorkflow)
		}
		if (action.Category != "" || action.ModelReason != "") && (a.Role != "po" || action.Type != "queue_work_item") {
			return fmt.Errorf("%w: model category is only available for work items", errWorkflow)
		}
		if a.Role == "root" && j.Kind == "task_blocked" && action.Type == "request_approval" && len(result.Actions) != 1 {
			return fmt.Errorf("%w: Root hold approval must be requested alone", errWorkflow)
		}
		if len(action.DependsOn) != 0 && action.Type != "queue_work_item" && !(action.Type == "request_approval" && runtimeapi.ScopedProjectDecisionAllowed(j.Request)) {
			return fmt.Errorf("%w: dependencies require a work item", errWorkflow)
		}
	}
	if j.Kind == projectReportRecovery {
		if a.ID != root || len(result.Actions) != 0 || len(files) != 0 {
			return fmt.Errorf("%w: report recovery permits only a summary and exact attachment nominations", errWorkflow)
		}
		return s.relayRecoveredProjectReport(tx, a, j, result.Text, result.Attachments)
	}
	if j.Kind == "po_followup" {
		var parentHoldProgress int
		if err := tx.QueryRow(`SELECT count(*) FROM po_parent_hold_progress_recoveries WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&parentHoldProgress); err != nil {
			return err
		}
		if parentHoldProgress != 0 {
			valid := len(result.Actions) == 0 || len(result.Actions) == 1 && (result.Actions[0].Type == "hold_task" || result.Actions[0].Type == "report_progress") || len(result.Actions) == 2 && result.Actions[0].Type == "hold_task" && result.Actions[1].Type == "report_progress"
			if a.Role != "po" || !valid || len(files) != 0 || len(result.Attachments) != 0 {
				return fmt.Errorf("%w: recovery permits only a hold and progress", errWorkflow)
			}
			result.Text = ""
		}
		var holdReview int
		if err := tx.QueryRow(`SELECT count(*) FROM po_child_hold_progress_recoveries WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&holdReview); err != nil {
			return err
		}
		if holdReview != 0 {
			var parentReceiptOnly int
			if err := tx.QueryRow(`SELECT count(*) FROM po_child_receipt_recoveries WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&parentReceiptOnly); err != nil {
				return err
			}
			validHold := len(result.Actions) == 1 && result.Actions[0].Type == "hold_task"
			validReview := len(result.Actions) >= 2 && len(result.Actions) <= 3 && result.Actions[0].Type == "accept_result" && result.Actions[1].Type == "report" && (len(result.Actions) == 2 || result.Actions[2].Type == "report_progress")
			if parentReceiptOnly != 0 {
				validHold = false
				validReview = validReview && len(result.Actions) == 2
			}
			if a.Role != "po" || (!validHold && !validReview) || len(files) != 0 || len(result.Attachments) != 0 {
				return fmt.Errorf("%w: recovery permits only a hold or the child receipt review", errWorkflow)
			}
			result.Text = ""
		}
		var approvalPlanning int
		if err := tx.QueryRow(`SELECT count(*) FROM approval_planning_recoveries WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&approvalPlanning); err != nil {
			return err
		}
		if approvalPlanning != 0 {
			var target, workspace string
			e := tx.QueryRow(`SELECT worker_id,workspace_job_id FROM approval_progress_targets WHERE source_id=?`, j.Source).Scan(&target, &workspace)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			work, progress := 0, 0
			for _, action := range result.Actions {
				switch action.Type {
				case "queue_work_item":
					if target != "" && (action.Recipient != target || action.ReuseWorkspaceJob != workspace) {
						return fmt.Errorf("%w: approval recovery target or workspace changed", errWorkflow)
					}
					work++
				case "report_progress":
					progress++
				default:
					return fmt.Errorf("%w: approval recovery permits one new work item and optional progress", errWorkflow)
				}
			}
			if a.Role != "po" || work > 1 || progress > 1 || len(files) != 0 || len(result.Attachments) != 0 {
				return fmt.Errorf("%w: approval recovery permits one new work item and optional progress", errWorkflow)
			}
			result.Text = ""
		}
		var childReceiptOnly int
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_child_receipt_recoveries WHERE source_id=? AND task_id=?)+(SELECT count(*) FROM po_child_receipt_corrections WHERE source_id=? AND task_id=?)`, j.Source, j.Task, j.Source, j.Task).Scan(&childReceiptOnly); err != nil {
			return err
		}
		if childReceiptOnly != 0 {
			var strictReuse int
			if err := tx.QueryRow(`SELECT count(*) FROM po_child_receipt_recoveries r JOIN jobs failed ON failed.id=r.review_job_id WHERE r.source_id=? AND r.task_id=? AND failed.diagnostic=?`, j.Source, j.Task, legacyChildReusePlanningDiagnostic).Scan(&strictReuse); err != nil {
				return err
			}
			if a.Role != "po" || len(result.Actions) < 2 || len(result.Actions) > 3 || result.Actions[0].Type != "accept_result" || result.Actions[1].Type != "report" || (len(result.Actions) == 3 && result.Actions[2].Type != "report_progress") || len(files) != 0 || len(result.Attachments) != 0 {
				return &incompleteReceiptCorrection{}
			}
			if strictReuse != 0 && len(result.Actions) != 2 {
				return fmt.Errorf("%w: recovered receipt permits only accept_result and report", errWorkflow)
			}
			result.Text = ""
		}
		var reportOnly int
		if err := tx.QueryRow(`SELECT count(*) FROM po_report_recoveries WHERE source_id=? AND task_id=?`, j.Source, j.Task).Scan(&reportOnly); err != nil {
			return err
		}
		if reportOnly != 0 {
			if a.Role != "po" || len(result.Actions) != 1 || result.Actions[0].Type != "report" || (result.Actions[0].Recipient != "" && result.Actions[0].Recipient != root) || len(files) != 0 || len(result.Attachments) != 0 {
				return fmt.Errorf("%w: recovery permits only the parent report", errWorkflow)
			}
			// The action is the sole authorized output; retain raw result in the job receipt.
			result.Text = ""
		}
	}
	for _, action := range result.Actions {
		if durablePlanRows && isPlanLocalAction(action) {
			continue
		}
		if action.Task != "" && action.Type != "resolve_hold" && !(a.Role == "po" && action.Type == runtimeapi.TransferSnapshotWorkAction && runtimeapi.SnapshotTransferAllowed(j.Request)) && !(a.ID == root && j.Request.LocalHoldSupervisor && action.Type == "investigate_hold") && !(a.ID == root && action.Type == "fast_delegate" && j.Kind == "operator_message") && !(a.ID == root && j.Kind == "root_coordination" && action.Type == "answer_po_decision" && action.Task == j.Task) {
			return fmt.Errorf("%w: task field is reserved for resolve_hold", errWorkflow)
		}
		if action.ReplyTo != "" && action.Type != runtimeapi.ForwardWorkerQuestionAction && action.Type != "post_group" && !(a.Role == "root" && action.Type == "delegate") && !(a.Role == "root" && j.Request.LocalHoldSupervisor && action.Type == "request_approval") && !(a.Role == "po" && j.Request.ArtifactRecovery && action.Type == "request_artifact") {
			return fmt.Errorf("%w: reply_to is reserved for project group posts", errWorkflow)
		}
		if action.Type == "resolve_hold" && len(result.Actions) != 1 {
			return fmt.Errorf("%w: resolve_hold must be a separate action", errWorkflow)
		}
	}
	if a.Role == "po" {
		hold, advance := false, false
		for _, action := range result.Actions {
			switch action.Type {
			case "hold_task":
				hold = true
			case "accept_result", "report", "queue_worker", "queue_work_item", "create_worker", "create_one_shot_worker", "request_approval":
				advance = true
			}
		}
		if hold && advance {
			return &reviewConflictError{}
		}
	}
	if j.Kind == groupMessageKind {
		return s.groupMessageResult(tx, a, j, result, files)
	}
	if j.Request.POIntake && j.Kind == "operator_message" && len(result.Actions) > 0 {
		if len(result.Actions) > 1 || len(files) != 0 || len(result.Attachments) != 0 {
			return fmt.Errorf("%w: operator work proposal must be separate", errWorkflow)
		}
		if len(result.Actions) == 1 {
			if err := s.proposeOperatorWork(tx, a, j, result.Actions[0]); err != nil {
				if !errors.Is(err, errMatchingOperatorWork) {
					return err
				}
				result.Text = "Matching tracked work already exists. Review its status before creating another task."
			}
		}
		if strings.TrimSpace(result.Text) != "" {
			_, err := outputMessage(tx, a, operator, j, result.Text, nil)
			return err
		}
		return nil
	}
	if j.Kind == "po_evidence" {
		return s.consumePOEvidence(tx, j, a, result, files)
	}
	if j.Kind == "po_uncertain_evidence" {
		return s.consumeUncertainEvidence(tx, a, j, result, files)
	}
	if j.Kind == "po_hold_investigation" {
		return s.consumeLocalHoldInvestigation(tx, a, j, result, files)
	}
	if j.Kind == "root_backlog" || j.Kind == "po_evidence" {
		return s.applyRootBacklog(tx, a, j, result, files)
	}
	if j.Kind == "root_independent_backlog" {
		return s.applyIndependentBacklog(tx, a, j, result, files)
	}
	if a.Role == "worker" {
		return s.workerResult(tx, j, a, result, files)
	}
	if j.Kind == "root_coordination" {
		return s.answerPODecision(tx, j, a, result, files)
	}
	if j.Kind == "po_coordination" {
		return s.applyPOCoordination(tx, j, a, result, files)
	}
	durablePlan, remaining, err := s.saveProjectPlan(tx, j, a, result.Actions)
	if err != nil {
		return err
	}
	result.Actions = remaining

	// Only an explicit PO report authorizes moving its declared files from
	// commentary to the accepted deliverable.
	var reportFiles []attachmentData
	if a.Role == "po" {
		for _, action := range result.Actions {
			if action.Type == "report" {
				reportFiles, files = files, nil
				break
			}
		}
	}
	recipient := operator
	internalTaskWake := false
	if a.ID == root && j.Kind == "task_blocked" {
		var count int
		if err := tx.QueryRow(`SELECT count(*) FROM task_internal_wakes WHERE source_id=?`, j.Source).Scan(&count); err != nil {
			return err
		}
		internalTaskWake = count != 0
		if internalTaskWake {
			recipient = root
			// Only the Root turn bound to a pre-apply correction escalation
			// reports to the operator; its text is delivered there instead.
			bound, err := s.deliverPreapplyCorrectionReport(tx, a, j, result, files)
			if bound || err != nil {
				return err
			}
		}
	}
	if a.Role == "po" && j.Kind != "operator_message" {
		recipient = root
		if j.Kind == "review" && j.Request.IndependentReviewIsolation && protectedStalledReceiptProse(j.Request, receiptSource) {
			recipient = a.ID
		}
	}
	if a.Role == "root" && j.Kind == "project_report" {
		if err := s.relayProjectReport(tx, a, j, result.Text, files); err != nil {
			return err
		}
	} else if a.ID == root && j.Kind == "task_blocked" && len(result.Actions) == 1 && result.Actions[0].Type == "resolve_hold" {
		// A successful Root-owned decision is delivered to the PO by the action, not the operator.

	} else if strings.TrimSpace(result.Text) != "" || len(files) > 0 || (a.Role == "po" && j.Kind == "operator_message" && len(result.Attachments) > 0) {
		text, outputFiles := result.Text, files
		if a.Role == "po" && j.Kind != "operator_message" && recipient == root {
			protected, err := poHasPrivateOperatorInput(tx, j, a)
			if err != nil {
				return err
			}
			if protected {
				if _, err := outputMessage(tx, a, a.ID, j, result.Text, files); err != nil {
					return err
				}
				text = "A task turn completed; details remain private to the operator and project owner."
				outputFiles = nil
			}
		}
		id, err := outputMessage(tx, a, recipient, j, text, outputFiles)
		if err != nil {
			return err
		}
		if a.Role == "po" && j.Kind == "operator_message" && len(result.Attachments) > 0 {
			if err := s.sharePOReplyEvidence(tx, j, id, result.Attachments); err != nil {
				return err
			}
		}
		if a.ID == root && j.Kind == "task_blocked" && !internalTaskWake {
			if _, err := tx.Exec(`UPDATE task_holds SET root_message_id=? WHERE root_source_id=? AND status='active'`, id, j.Source); err != nil {
				return err
			}
		}
		if a.Role == "po" && j.Kind != "operator_message" && recipient == root {
			if _, err := tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, id); err != nil {
				return err
			}
		}
	}
	planningJob := j
	var childParent string
	if a.Role == "po" {
		err := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, j.Task).Scan(&childParent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	hasPlanning := false
	for _, action := range result.Actions {
		if action.Type == "queue_work_item" || action.Type == "create_worker" || action.Type == "create_one_shot_worker" {
			hasPlanning = true
		}
	}
	if childParent != "" && hasPlanning {
		if _, err := activeReviewWorker(tx, j, a.ID); err != nil {
			return err
		}
		planningJob.Task = childParent
		if err := parentTaskOwned(tx, planningJob, a); err != nil {
			if errors.Is(err, errWorkflow) {
				return &childPlanningConflictError{}
			}
			return err
		}
		if _, err := s.poAssignmentSource(tx, planningJob, a.ID); err != nil {
			return err
		}
	}
	completedChildInResult := false
	heldInResult := false
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < len(result.Actions); i++ {
			action := result.Actions[i]
			if j.Kind == "assignment" && action.Type == "queue_worker" {
				var n int
				if err := tx.QueryRow(`SELECT count(*) FROM direct_root_assignments WHERE task_id=?`, j.Task).Scan(&n); err != nil {
					return err
				}
				if n != 0 {
					return fmt.Errorf("%w: direct assignments require queue_work_item", errWorkflow)
				}
			}
			planning := childParent != "" && hasPlanning && (action.Type == "queue_work_item" || action.Type == "create_worker" || action.Type == "create_one_shot_worker")
			if (pass == 0 && planning) || (pass == 1 && !planning) {
				continue
			}
			if j.Kind == "approval_denied" && (action.Type == "queue_work_item" || action.Type == "queue_worker" || action.Type == "create_worker" || action.Type == "create_one_shot_worker") {
				return fmt.Errorf("%w: operator approval must be requested separately and a denial cannot dispatch work", errWorkflow)
			}
			if action.Type == "queue_work_item" || action.Type == "queue_worker" || action.Type == "create_worker" || action.Type == "create_one_shot_worker" {
				var pending int
				if err := tx.QueryRow(`SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, planningJob.Task).Scan(&pending); err != nil {
					return err
				}
				if pending != 0 {
					return fmt.Errorf("%w: task has a pending operator approval", errWorkflow)
				}
			}
			if action.Type == "request_approval" && len(result.Actions) != 1 {
				if a.Role == "po" && (j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup") {
					return workItemPlanning(fmt.Sprintf("%v: operator approval must be requested separately and a denial cannot dispatch work", errWorkflow))
				}
				return fmt.Errorf("%w: operator approval must be requested separately and a denial cannot dispatch work", errWorkflow)
			}
			if planning {
				var status string
				if err := tx.QueryRow(`SELECT status FROM tasks WHERE id=? AND project_id=? AND owner_id=?`, j.Task, j.Project, a.ID).Scan(&status); err != nil {
					return err
				}
				if status != "completed" {
					return &childPlanningConflictError{}
				}
				if err := s.applyAction(tx, a, planningJob, action); err != nil {
					return err
				}
			} else {
				if action.Type == "report_progress" && (completedChildInResult || heldInResult || parentAttachmentCorrection) {
					if err := s.reportPOProgress(tx, j, a, action, completedChildInResult, heldInResult || parentAttachmentCorrection); err != nil {
						return err
					}
				} else {
					var approvalIDs []string
					if a.Role == "po" && action.Type == "request_approval" {
						var err error
						approvalIDs, err = s.approvalAttachmentIDs(tx, j, result)
						if err != nil {
							return err
						}
					}
					var initialGoal *runtimeapi.Action
					if a.ID == root && j.Kind == "operator_message" && action.Type == "create_project" && i+1 < len(result.Actions) {
						next := &result.Actions[i+1]
						if next.Type == "set_project_goal" && next.Project == action.Project {
							initialGoal = next
							i++
						}
					}
					if err := s.applyActionWithApproval(tx, a, j, action, initialGoal, approvalIDs, reportFiles...); err != nil {
						return err
					}
				}
				if childParent != "" && action.Type == "report" {
					completedChildInResult = true
				}
				if action.Type == "hold_task" {
					heldInResult = true
				}
			}
		}
	}
	if a.Role == "root" {
		if _, err := tx.Exec(`UPDATE direct_root_assignments SET goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=direct_root_assignments.project_id),''), goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=direct_root_assignments.project_id),'') WHERE root_job_id=?`, j.ID); err != nil {
			return err
		}
	}
	if a.Role == "po" {
		if completedChildInResult {
			if err := s.applyChildReviewExtras(tx, j, a, childParent, childExtras); err != nil {
				return err
			}
			if err := s.reconcileProjectPlans(tx, j.Project); err != nil {
				return err
			}
		}
		if handled, err := finishAcceptedBacklogSlice(tx, j, a, result); handled || err != nil {
			return err
		}
		if err := s.maybeFollowParent(tx, j); err != nil {
			return err
		}
		if j.Request.FastHandoff || durablePlan {
			return nil
		}
		if childParent == "" {
			for _, action := range result.Actions {
				if action.Type == "queue_work_item" {
					return s.followWorkPlanning(tx, j, a)
				}
			}
		}
	}
	if j.Kind == "po_followup" {
		var correction int
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM po_parent_attachment_corrections WHERE source_id=? AND task_id=?)+(SELECT count(*) FROM po_parent_attachment_second_corrections WHERE source_id=? AND task_id=?)`, j.Source, j.Task, j.Source, j.Task).Scan(&correction); err != nil {
			return err
		}
		if correction != 0 {
			return nil
		}
	}
	if productionCorrection && len(result.Actions) == 1 && result.Actions[0].Type == "report_progress" {
		return nil
	}
	if j.Request.BlockedParentReceiptReview || recoveredSliceReview {
		return nil
	}
	return s.poFollowThrough(tx, j, a, result)
}

func (s *Service) groupMessageResult(tx *sql.Tx, a agent, j job, result runtimeapi.Result, files []attachmentData) error {
	if (a.Role != "po" && a.Role != "worker") || j.Task != "" || (len(result.Actions) != 0 && (!j.Request.POIntake || len(result.Actions) != 1 || len(files) != 0 || len(result.Attachments) != 0)) ||
		(strings.TrimSpace(result.Text) == "" && len(files) == 0 && len(result.Actions) == 0) {
		return fmt.Errorf("%w: project group response requires an addressed agent and text or attachments without orchestration actions", errWorkflow)
	}
	recipient := groupPrefix + j.Project
	var source string
	err := tx.QueryRow(`SELECT m.id FROM messages m JOIN projects p ON p.id=m.project_id
		WHERE m.id=? AND m.project_id=? AND m.recipient=? AND m.sender=? AND m.role='operator' AND m.task_id IS NULL
		AND (EXISTS(SELECT 1 FROM message_mentions target WHERE target.message_id=m.id AND target.agent_id=?) OR EXISTS(SELECT 1 FROM message_implicit_dispatch target WHERE target.message_id=m.id AND target.agent_id=?))
		AND (?='worker' OR p.po_id=?)`, j.Source, j.Project, recipient, operator, a.ID, a.ID, a.Role, a.ID).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: exact project group source unavailable", errWorkflow)
	}
	if err != nil {
		return err
	}
	if len(result.Actions) == 1 {
		if err := s.proposeOperatorWork(tx, a, j, result.Actions[0]); err != nil {
			if !errors.Is(err, errMatchingOperatorWork) {
				return err
			}
			result.Text = "Matching tracked work already exists. Review its status before creating another task."
		}
	}
	if strings.TrimSpace(result.Text) == "" && len(files) == 0 {
		return nil
	}
	id, err := outputMessage(tx, a, recipient, j, result.Text, files)
	if err != nil {
		return err
	}
	return attachGroupReply(tx, id, source, j.Project)
}

// attachGroupReply only links an extant message in the same project group.
// A missing or inaccessible target leaves the new message standalone.
func attachGroupReply(tx *sql.Tx, messageID, parentID, project string) error {
	if parentID == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) SELECT child.id,parent.id FROM messages child JOIN messages parent ON parent.id=? AND parent.room_id=? AND parent.project_id=? WHERE child.id=? AND child.room_id=? AND child.project_id=? AND child.id<>parent.id`, parentID, groupPrefix+project, project, messageID, groupPrefix+project, project)
	return err
}

// Delegations quote only messages in the destination Root–PO conversation.
// Missing or inaccessible targets leave the new message standalone.
func attachDelegationReply(tx *sql.Tx, messageID, parentID, project, po string) error {
	if parentID == "" {
		return nil
	}
	room := directRoom(root, po)
	_, err := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) SELECT child.id,parent.id FROM messages child JOIN messages parent ON parent.id=? AND parent.room_id=? AND parent.project_id=? AND ((parent.sender=? AND parent.recipient=?) OR (parent.sender=? AND parent.recipient=?)) WHERE child.id=? AND child.room_id=? AND child.project_id=? AND child.sender=? AND child.recipient=? AND child.id<>parent.id`, parentID, room, project, root, po, po, root, messageID, room, project, root, po)
	return err
}

func shareAcceptedWorkerAttachments(tx *sql.Tx, j job, po, reportID string) error {
	var workerResultID string
	err := tx.QueryRow(`SELECT m.id FROM messages m JOIN agents w ON w.id=m.sender AND w.project_id=m.project_id
		JOIN messages report ON report.id=? AND report.task_id=m.task_id
		  AND report.project_id=m.project_id AND report.sender=m.recipient AND report.seq>m.seq
		WHERE m.task_id=? AND m.project_id=? AND m.recipient=? AND m.role='worker' AND w.role='worker'
		ORDER BY m.seq DESC LIMIT 1`, reportID, j.Task, j.Project, po).Scan(&workerResultID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: exact accepted worker result unavailable", errWorkflow)
	}
	if err != nil {
		return err
	}
	return shareTaskAttachments(tx, workerResultID, reportID)
}

func (s *Service) workerResult(tx *sql.Tx, j job, a agent, result runtimeapi.Result, files []attachmentData) error {
	if (j.Kind != "work" && j.Kind != "operator_message" && len(result.Actions) != 0) || (strings.TrimSpace(result.Text) == "" && len(files) == 0) {
		return fmt.Errorf("%w: worker must submit text or attachments without orchestration actions", errWorkflow)
	}
	if j.Kind == "operator_message" && j.Task == "" {
		var source string
		err := tx.QueryRow(`SELECT id FROM messages WHERE id=? AND sender=? AND recipient=?
			AND role='operator' AND project_id=? AND task_id IS NULL`, j.Source, operator, a.ID, j.Project).Scan(&source)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: exact operator conversation source unavailable", errWorkflow)
		}
		if err != nil {
			return err
		}
		if len(result.Actions) > 1 {
			return fmt.Errorf("%w: worker conversation permits one scoped share", errWorkflow)
		}
		if len(result.Actions) == 1 {
			action := result.Actions[0]
			if action.Type != "share_with_po" {
				return fmt.Errorf("%w: worker must submit text or attachments without orchestration actions", errWorkflow)
			}
			if action.Project != "" || action.Title != "" || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" || len(action.DependsOn) != 0 || strings.TrimSpace(action.Body) == "" || len(action.Body) > 4096 {
				return fmt.Errorf("%w: invalid worker evidence share", errWorkflow)
			}
			var po string
			err := tx.QueryRow(`SELECT p.po_id FROM projects p JOIN agents worker ON worker.id=? AND worker.role='worker' AND worker.project_id=p.id JOIN agents owner ON owner.id=p.po_id AND owner.role='po' AND owner.project_id=p.id JOIN messages m ON m.id=? AND m.sender=? AND m.recipient=worker.id AND m.role='operator' AND m.project_id=p.id AND m.room_id=? AND m.task_id IS NULL WHERE p.id=?`, a.ID, j.Source, operator, directRoom(operator, a.ID), j.Project).Scan(&po)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: worker evidence share unavailable", errWorkflow)
			}
			if err != nil {
				return err
			}
			id := newID()
			if err := addMessage(tx, id, a.ID, po, "worker", action.Body, j.Project, ""); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO worker_po_handoffs(message_id,source_id,job_id,project_id) VALUES(?,?,?,?)`, id, j.Source, j.ID, j.Project); err != nil {
				return err
			}
			if err := s.attachSupplementalShare(tx, j, action.PlanKey, id); err != nil {
				return err
			}
		}
		_, err = outputMessage(tx, a, operator, j, result.Text, files)
		return err
	}
	if j.Kind != "work" {
		return fmt.Errorf("%w: unsupported worker event", errWorkflow)
	}
	var revised bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM stalled_receipt_revisions WHERE work_job_id=?)", j.ID).Scan(&revised); err != nil {
		return err
	}
	if revised {
		_, current, err := stalledBacklogSliceCurrent(tx, j)
		if err != nil {
			return err
		}
		if !current || len(result.Actions) != 0 {
			return workItemPlanning("a receipt revision may return only its private result within the current saved scope")
		}
	}
	preview := false
	for _, action := range result.Actions {
		if action.Type == "send_operator_previews" {
			if preview || action.Project != "" || action.Title != "" || action.Body != "" || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" {
				return fmt.Errorf("%w: invalid operator preview action", errWorkflow)
			}
			preview = true
			continue
		}
		if action.Type != "post_group" {
			return fmt.Errorf("%w: worker must submit text or attachments without orchestration actions", errWorkflow)
		}
		if err := postGroupAction(tx, a, j, action); err != nil {
			return err
		}
	}
	var poID string
	if err := tx.QueryRow("SELECT po_id FROM projects WHERE id=?", j.Project).Scan(&poID); err != nil {
		return err
	}
	po, err := getAgent(tx, poID)
	if err != nil {
		return err
	}
	if err := moveTask(tx, j, "queued", "review", a.ID, po.ID); err != nil {
		return err
	}
	id, err := outputMessage(tx, a, po.ID, j, result.Text, files)
	if err != nil {
		return err
	}
	if revised {
		if _, err = tx.Exec("UPDATE stalled_receipt_revisions SET result_receipt_id=? WHERE work_job_id=? AND result_receipt_id IS NULL", id, j.ID); err != nil {
			return err
		}
	}
	if _, err = s.recordWorkerArtifactReplacement(tx, j, id); err != nil {
		return err
	}
	if preview {
		if err := deliverOperatorPreviews(tx, j, a, id, files); err != nil {
			return err
		}
	}
	return s.enqueue(tx, po, j.Project, j.Task, id, "review", "Check the worker result and its attachments before reporting.")
}

func outputMessage(tx *sql.Tx, a agent, recipient string, j job, text string, files []attachmentData) (string, error) {
	id := newID()
	if err := addMessage(tx, id, a.ID, recipient, a.Role, text, j.Project, j.Task); err != nil {
		return "", err
	}
	for _, file := range files {
		if _, err := tx.Exec("INSERT INTO attachments VALUES (?,?,?,?,?)", file.ID, id, file.Name, file.MediaType, file.Content); err != nil {
			return "", err
		}
	}
	return id, nil
}

func (s *Service) applyAction(tx *sql.Tx, a agent, j job, action runtimeapi.Action, reportFiles ...attachmentData) error {
	return s.applyActionWithApproval(tx, a, j, action, nil, nil, reportFiles...)
}

func (s *Service) applyActionWithApproval(tx *sql.Tx, a agent, j job, action runtimeapi.Action, initialGoal *runtimeapi.Action, approvalIDs []string, reportFiles ...attachmentData) error {
	if action.StandingGuidance != nil && (a.ID != root || j.Kind != "operator_message" || (action.Type != "delegate" && action.Type != "fast_delegate" && action.Type != "create_project" && action.Type != runtimeapi.RecordStandingGuidanceAction)) {
		return errWorkflow
	}

	if action.RetainedCheckout != nil {
		return workItemPlanning("retained checkout authority is valid only on the exact project-owner report request")
	}
	if a.ID == root && (j.Kind == "approval_approved" || j.Kind == "approval_denied") {
		if j.Project == "" || action.Project != "" && action.Project != j.Project {
			return fmt.Errorf("%w: a Root approval answer cannot authorize an action outside its recorded scope", errWorkflow)
		}
	}
	if action.Type == runtimeapi.ForwardWorkerQuestionAction {
		return s.forwardWorkerQuestion(tx, a, j, action)
	}
	if a.ID == root && action.Project != "" {
		if err := requireCurrentProjectSource(tx, action.Project, j.Source); err != nil {
			return err
		}
	}
	if action.ReuseWorkspaceJob != "" && action.Type != "queue_work_item" && action.Type != "request_root_decision" {
		return fmt.Errorf("%w: workspace reuse is only valid for work items", errWorkflow)
	}
	if len(action.Title) > 250 || len(action.Body) > 64*1024 {
		return fmt.Errorf("%w: action title or body exceeds limits", errWorkflow)
	}
	if a.ID == root && j.Kind == "task_blocked" && j.Request.LocalHoldSupervisor {
		if action.Type == "request_approval" {
			return s.requestLocalHoldOperatorDecision(tx, j, action)
		}
		if action.Type == "investigate_hold" {
			return s.investigateLocalHold(tx, a, j, action)
		}
		return s.delegateLocalSupervision(tx, a, j, action)
	}
	if action.Type == "request_approval" && (a.Role == "root" || a.Role == "po") {
		if a.Role == "root" && j.Kind == "task_blocked" {
			var internal int
			if err := tx.QueryRow(`SELECT count(*) FROM task_internal_wakes WHERE source_id=?`, j.Source).Scan(&internal); err != nil {
				return err
			}
			if internal != 0 {
				return s.requestRootHoldApproval(tx, j, action)
			}
		}
		if a.ID == root && j.Kind == "operator_message" && j.Project == "" && action.Project != "" {
			return fmt.Errorf("%w: ask your decision in private Root chat with the project named in the question and no project selected", errWorkflow)
		}
		if action.Project != "" && action.Project != j.Project || action.Recipient != "" && action.Recipient != operator ||
			strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" {
			return fmt.Errorf("%w: invalid operator approval scope or reason", errWorkflow)
		}
		if len(action.DependsOn) != 0 {
			current, err := projectPlanCurrent(tx, j)
			if err != nil {
				return err
			}
			if !current {
				return workItemPlanning("scoped project decision requires current Root assignment authority")
			}
		}
		id := newID()
		if _, err := tx.Exec("INSERT INTO approvals VALUES (?,?,?,?,?,?,'pending')",
			id, nullIfEmpty(j.Project), nullIfEmpty(j.Task), a.ID, action.Title, action.Body); err != nil {
			return err
		}
		if a.ID == root && j.Kind == "project_report" {
			if _, err := tx.Exec(`INSERT INTO project_report_decisions(approval_id,report_message_id) VALUES(?,?)`, id, j.Source); err != nil {
				return err
			}
		}
		if a.Role == "po" && j.Task != "" {
			if _, err := tx.Exec(`INSERT INTO approval_origins(approval_id,requester_job_id,parent_task_id,po_id) VALUES(?,?,?,?)`, id, j.ID, j.Task, a.ID); err != nil {
				return err
			}
		}
		if a.Role == "po" {
			if len(action.DependsOn) != 0 {
				if err := s.recordProjectApprovalSubjects(tx, j, id, action.DependsOn); err != nil {
					return err
				}
			}
			return deliverApprovalWithAttachments(tx, id, j.Project, j.Task, action.Title, action.Body, approvalIDs)
		}
		return deliverRootApproval(tx, id, j.Project, j.Task, action.Title, action.Body, approvalIDs)
	}
	if a.Role == "root" && j.Kind == "task_blocked" && action.Type == "resolve_hold" {
		return s.resolveHold(tx, j, action)
	}
	if a.Role == "root" && (j.Kind == "operator_message" || j.Kind == "approval_approved") {
		switch action.Type {
		case "handoff_evidence":
			return s.handoffEvidence(tx, j, action)
		case "resolve_hold":
			return s.resolveHold(tx, j, action)
		case "set_project_goal", "set_project_goal_status":
			return setProjectGoal(tx, action)
		case runtimeapi.RecordStandingGuidanceAction:
			if action.StandingGuidance == nil || !offeredStandingGuidanceProject(j.Request, action.Project) {
				return errWorkflow
			}
			if err := recordRootStandingDirection(tx, j, action.Project, "", action.StandingGuidance.Texts, action.StandingGuidance.Supersedes, action.StandingGuidance.ProjectWide, true); err != nil {
				return standingDirectionActionError(err)
			}
			return nil
		case "delegate", "delegate_decision", "create_project":
			return s.rootAssignmentWithGoal(tx, a, j, action, initialGoal)
		case "fast_delegate":
			return s.fastDelegate(tx, a, j, action)
		case "stop_project", "resume_project":
			if !projectID.MatchString(action.Project) || action.Recipient != "" {
				return fmt.Errorf("%w: stop or resume requires an exact project ID", errWorkflow)
			}
			_, err := updateStop(tx, action.Project, action.Type == "stop_project")
			if errors.Is(err, errAbsent) {
				err = fmt.Errorf("%w: project does not exist", errWorkflow)
			}
			if err == nil && action.Type == "resume_project" {
				err = s.reconcileProjectWakes(tx, action.Project)
			}
			return err
		}
	}
	if a.Role == "po" && action.Type == "post_group" && j.Kind != "operator_message" {
		return postGroupAction(tx, a, j, action)
	}
	if a.Role != "po" || j.Task == "" || (action.Project != "" && action.Project != j.Project) {
		return fmt.Errorf("%w: action %q outside role or task scope", errWorkflow, action.Type)
	}
	switch action.Type {
	case "request_root_decision":
		err := s.requestRootDecision(tx, j, a, action)
		if errors.Is(err, errWorkflow) {
			return &coordinationRequestError{cause: err}
		}
		return err
	case "hold_task":
		return s.poHoldAction(tx, j, a, action)
	case "retire_plan_row":
		if err := parentTaskOwned(tx, j, a); err != nil {
			return err
		}
		return s.retirePlanRow(tx, j, a, action)
	case "report_progress":
		return s.reportPOProgress(tx, j, a, action, false, false)
	case "queue_worker":
		return s.queueWorker(tx, j, a, action)
	case "create_worker", "create_one_shot_worker":
		return s.createProjectWorker(tx, j, a, action)
	case "queue_work_item":
		return s.queuePOWorkItem(tx, j, a, action)
	case runtimeapi.TransferSnapshotWorkAction:
		return s.transferSnapshotWork(tx, j, a, action)
	case "accept_result":
		if j.Kind == "po_followup" && action.Recipient != "" {
			var matched int
			err := tx.QueryRow(`SELECT count(DISTINCT c.id) FROM po_work_items i
				JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=? AND parent.owner_id=? AND parent.status='assigned'
				JOIN tasks c ON c.id=i.child_task_id AND c.project_id=? AND c.status='completed' AND c.owner_id=?
				JOIN projects p ON p.id=c.project_id AND p.po_id=?
				JOIN agents w ON w.id=? AND w.project_id=c.project_id AND w.role='worker'
				JOIN messages m ON m.task_id=c.id AND m.project_id=c.project_id AND m.sender=w.id AND m.recipient=? AND m.role='worker'
				JOIN jobs r ON r.source_id=m.id AND r.task_id=c.id AND r.project_id=c.project_id AND r.agent_id=? AND r.kind='review' AND r.status='completed' AND COALESCE(r.diagnostic,'')=''
				JOIN messages report ON report.task_id=c.id AND report.project_id=c.project_id AND report.sender=? AND report.recipient IN (?,?) AND report.role='po' AND report.seq>m.seq
				WHERE i.parent_task_id=?`, j.Project, a.ID, j.Project, a.ID, a.ID, action.Recipient, a.ID, a.ID, a.ID, a.ID, root, j.Task).Scan(&matched)
			if err != nil {
				return err
			}
			if matched == 1 {
				return nil
			}
			if matched > 1 {
				return workItemPlanning("completed child recipient is ambiguous; accept each result only in its receipt-pinned child review, and plan or report the parent separately")
			}
		}
		parentErr := parentTaskOwned(tx, j, a)
		if parentErr != nil && !errors.Is(parentErr, errWorkflow) {
			return parentErr
		}
		if parentErr == nil {
			return workItemPlanning("accept worker results only in the receipt-pinned child review; the parent must plan independent work or report a blocker")
		}
		worker, err := activeReviewWorker(tx, j, a.ID)
		if err != nil {
			return err
		}
		if action.Recipient != "" && action.Recipient != worker {
			return fmt.Errorf("%w: accept_result recipient differs from the active review worker", errWorkflow)
		}
		return moveTask(tx, j, "review", "accepted", a.ID, a.ID)
	case "report":
		if strings.TrimSpace(action.Body) == "" {
			return fmt.Errorf("%w: report requires Root and a body", errWorkflow)
		}
		var pendingApproval int
		if err := tx.QueryRow(`SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, j.Task).Scan(&pendingApproval); err != nil {
			return err
		}
		if pendingApproval != 0 {
			return fmt.Errorf("%w: task has a pending operator approval", errWorkflow)
		}
		var parent string
		err := tx.QueryRow("SELECT parent_task_id FROM po_work_items WHERE child_task_id=?", j.Task).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if parent != "" {
			worker, err := activeReviewWorker(tx, j, a.ID)
			if err != nil {
				return err
			}
			if action.Recipient != "" && action.Recipient != root && action.Recipient != worker {
				return fmt.Errorf("%w: child report recipient differs from the reviewed worker", errWorkflow)
			}
			if err := moveTask(tx, j, "accepted", "completed", a.ID, a.ID); err != nil {
				return err
			}
			reportID, err := recordAcceptedTaskReport(tx, a, j, a.ID, action.Body, reportFiles)
			if err != nil {
				return err
			}
			// The review has already validated the exact current receipt above.
			// Approval turns can include a separate operator selection, so leave
			// their existing attachment behavior unchanged.
			source := ""
			switch j.Kind {
			case "review":
				source, err = stalledReviewReceiptSource(tx, j)
				if err != nil {
					return err
				}
			case "po_followup":
				follow, err := readPOFollowup(tx, j.Source)
				if err != nil {
					return err
				}
				source = follow.review
			}
			if source != "" {
				return shareTaskAttachments(tx, source, reportID)
			}
			return nil
		}
		if action.Recipient != "" && action.Recipient != root {
			return fmt.Errorf("%w: report requires Root and a body", errWorkflow)
		}
		var unanswered bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_product_questions WHERE parent_id=? AND assessment_id IS NULL)", j.Task).Scan(&unanswered); err != nil {
			return err
		}
		if unanswered {
			return workItemPlanning("assess the outstanding product question before completing this parent")
		}
		var pendingPlan int
		if err := tx.QueryRow(`SELECT count(*) FROM backlog_snapshots b JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id LEFT JOIN tasks c ON c.id=i.child_id WHERE b.parent_id=? AND b.status='planning' AND (i.disposition='' OR i.disposition='blocked' OR (i.disposition='ready' AND (c.id IS NULL OR c.status!='completed')))`, j.Task).Scan(&pendingPlan); err != nil {
			return err
		}
		var pendingPreparation bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshots b
			JOIN backlog_issue_preparations prep ON prep.snapshot_id=b.id
			LEFT JOIN tasks child ON child.id=prep.child_id
			LEFT JOIN accepted_task_reports receipt ON receipt.task_id=child.id
			WHERE b.parent_id=? AND b.status='planning'
			AND (child.id IS NULL OR child.status<>'completed' OR receipt.task_id IS NULL))`, j.Task).Scan(&pendingPreparation); err != nil {
			return err
		}

		if pendingPlan != 0 || pendingPreparation {
			return fmt.Errorf("%w: pinned backlog has unfinished or blocked items", errWorkflow)
		}
		var planned, openPlan int
		if err := tx.QueryRow(`SELECT count(*),COALESCE(sum(CASE WHEN `+incompletePlanRow+` THEN 1 ELSE 0 END),0)
			FROM po_assignment_plans plan JOIN po_assignment_plan_rows r ON r.plan_job_id=plan.job_id AND r.item_key<>''
			LEFT JOIN tasks child ON child.id=r.child_task_id WHERE plan.parent_task_id=?`, j.Task).Scan(&planned, &openPlan); err != nil {
			return err
		}
		if openPlan != 0 {
			return fmt.Errorf("%w: assignment plan has unfinished or blocked items", errWorkflow)
		}
		var total, incomplete int
		if err := tx.QueryRow(`SELECT count(*),COALESCE(sum(CASE WHEN c.status!='completed' THEN 1 ELSE 0 END),0) FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=?`, j.Task).Scan(&total, &incomplete); err != nil {
			return err
		}
		decision, err := poDecisionAssigned(tx, j.Task)
		if err != nil {
			return err
		}
		if decision {
			if total != 0 || planned != 0 {
				return fmt.Errorf("%w: a decision-only assignment cannot complete project work", errWorkflow)
			}
			if err := finishPODecision(tx, j, a); err != nil {
				return err
			}
		} else if total > 0 || planned > 0 {
			if incomplete != 0 {
				return fmt.Errorf("%w: required work items are incomplete", errWorkflow)
			}
			if err := moveTask(tx, j, "assigned", "completed", a.ID, a.ID); err != nil {
				return err
			}
		} else if err := moveTask(tx, j, "accepted", "completed", a.ID, a.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE backlog_snapshots SET status='completed' WHERE parent_id=? AND status='planning'`, j.Task); err != nil {
			return err
		}
		if err := workflowNotice(tx, j.Project, "complete:"+j.ID, "The project owner completed the task and sent the report to Root."); err != nil {
			return err
		}
		id, err := recordAcceptedTaskReport(tx, a, j, root, action.Body, reportFiles)
		if err != nil {
			return err
		}
		if j.reportDecision != nil {
			if err := s.createPOReportDecision(tx, j, id, *j.reportDecision); err != nil {
				return err
			}
		}
		var reconsidered bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM (`+acceptedPlanSupersessions+`) WHERE prior_parent_id=?)`, j.Task).Scan(&reconsidered); err != nil {
			return err
		}
		if total > 0 || reconsidered {
			// Forward only the latest worker receipt behind each completed child report.
			_, err = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
			 SELECT ?,links.attachment_id FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id AND c.status='completed'
			 JOIN messages m ON m.id=(SELECT w.id FROM messages w JOIN agents wa ON wa.id=w.sender AND wa.project_id=w.project_id AND wa.role='worker' WHERE w.task_id=c.id AND w.project_id=c.project_id AND w.recipient=? AND w.role='worker' ORDER BY w.seq DESC LIMIT 1)
			 JOIN message_attachments links ON links.message_id=m.id
			 WHERE i.parent_task_id=? AND EXISTS(SELECT 1 FROM messages r WHERE r.task_id=c.id AND r.project_id=c.project_id AND r.sender=? AND r.recipient=? AND r.role='po' AND r.seq>m.seq)
			 ON CONFLICT(message_id,attachment_id) DO NOTHING`, id, a.ID, j.Task, a.ID, a.ID)
			if err != nil {
				return err
			}
			if err := shareAcceptedChildReportAttachments(tx, j, a.ID, id); err != nil {
				return err
			}
		} else if !decision {
			if err := shareAcceptedWorkerAttachments(tx, j, a.ID, id); err != nil {
				return err
			}
		}
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		if err := s.enqueue(tx, manager, j.Project, j.Task, id, "project_report", action.Body); err != nil {
			return err
		}
		if decision {
			return nil
		}
		return recordRootBacklogCandidate(tx, j, id)
	default:
		return fmt.Errorf("%w: unsupported action %q", errWorkflow, action.Type)
	}
}

func activeReviewWorker(tx *sql.Tx, j job, po string) (string, error) {
	if j.Kind != "review" && j.Kind != "approval_approved" && j.Kind != "po_followup" {
		return "", fmt.Errorf("%w: accept_result requires the active review", errWorkflow)
	}
	var message, worker string
	var seq int64
	err := tx.QueryRow(`SELECT m.id,m.sender,m.seq FROM messages m
		JOIN agents w ON w.id=m.sender AND w.project_id=m.project_id AND w.role='worker'
		JOIN projects p ON p.id=m.project_id AND p.po_id=m.recipient
		WHERE m.task_id=? AND m.project_id=? AND m.recipient=? AND m.role='worker'
		ORDER BY m.seq DESC LIMIT 1`, j.Task, j.Project, po).Scan(&message, &worker, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: active worker result unavailable", errWorkflow)
	}
	if err != nil {
		return "", err
	}
	if j.Kind == "review" || j.Kind == "po_followup" {
		source, err := stalledReviewReceiptSource(tx, j)
		if err != nil {
			return "", err
		}
		if j.Kind == "po_followup" {
			f, err := readPOFollowup(tx, j.Source)
			if err != nil {
				return "", err
			}
			source = f.review
		}
		if source != message {
			return "", fmt.Errorf("%w: review source differs from the current worker result", errWorkflow)
		}
	} else {
		var approved int
		err = tx.QueryRow(`SELECT 1 FROM messages WHERE id=? AND task_id=? AND project_id=?
			AND sender=? AND recipient=? AND role='operator' AND seq>?`,
			j.Source, j.Task, j.Project, operator, po, seq).Scan(&approved)
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: approved review source differs from the current worker result", errWorkflow)
		}
		if err != nil {
			return "", err
		}
	}
	return worker, nil
}

func (s *Service) rootAssignment(tx *sql.Tx, a agent, j job, action runtimeapi.Action) error {
	return s.rootAssignmentWithGoal(tx, a, j, action, nil)
}

func (s *Service) rootAssignmentWithGoal(tx *sql.Tx, a agent, j job, action runtimeapi.Action, initialGoal *runtimeapi.Action) error {
	if err := validateDisplayName(action.Project); err != nil {
		return fmt.Errorf("%w: project/channel name %v", errWorkflow, err)
	}
	if !projectID.MatchString(action.Project) || strings.TrimSpace(action.Title) == "" ||
		strings.TrimSpace(action.Body) == "" {
		return fmt.Errorf("%w: assignment needs project ID, title and body", errWorkflow)
	}
	var poID string
	err := tx.QueryRow("SELECT po_id FROM projects WHERE id=?", action.Project).Scan(&poID)
	if action.Type == "create_project" {
		if err == nil {
			return fmt.Errorf("%w: a new project requires an unused ID", errWorkflow)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Creation always provisions a fresh PO. Only delegation uses a proposed recipient.
		poID = newID()
		if _, err := tx.Exec("INSERT INTO projects(id,name,po_id,workspace) VALUES (?,?,?,?)",
			action.Project, action.Project, poID, s.workspace(action.Project)); err != nil {
			return err
		}
		for _, member := range []agent{{ID: poID, Name: action.Project + "-PO", Role: "po", Model: s.opts.POModel}} {
			if err := validateDisplayName(member.Name); err != nil {
				return fmt.Errorf("%w: agent name %v", errWorkflow, err)
			}
			if _, err := tx.Exec("INSERT INTO agents VALUES (?,?,?,?,?,?)",
				member.ID, member.Name, member.Role, action.Project, member.Model, s.opts.Effort); err != nil {
				return err
			}
		}
	} else {
		if errors.Is(err, sql.ErrNoRows) || (err == nil && action.Recipient != "" && action.Recipient != poID) {
			return fmt.Errorf("%w: delegation requires the existing project and its PO", errWorkflow)
		}
		if err != nil {
			return err
		}
	}
	if initialGoal != nil {
		// The goal uses its ordinary validation and is visible when enqueue builds the PO request.
		if err := s.applyAction(tx, a, j, *initialGoal); err != nil {
			return err
		}
	}
	po, err := getAgent(tx, poID)
	if err != nil {
		return err
	}
	if po.Role != "po" || po.Project != action.Project {
		return fmt.Errorf("%w: project owner unavailable", errWorkflow)
	}
	var stopped int
	if err = tx.QueryRow(`SELECT stopped FROM projects WHERE id=?`, action.Project).Scan(&stopped); err != nil {
		return err
	}
	if stopped != 0 {
		return fmt.Errorf("%w: project is stopped", errWorkflow)
	}
	task, id := newID(), newID()
	if _, err := tx.Exec("INSERT INTO tasks VALUES (?,?,?,'assigned',?)", task, action.Project, action.Title, po.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO task_origins VALUES (?,?)", task, j.Source); err != nil {
		return err
	}
	if err := addMessage(tx, id, a.ID, po.ID, a.Role, action.Body, action.Project, task); err != nil {
		return err
	}
	if err := attachDelegationReply(tx, id, action.ReplyTo, action.Project, po.ID); err != nil {
		return err
	}
	if err := recordDirectRootAssignment(tx, j, action.Project, task, po.ID, id); err != nil {
		return err
	}
	if err := saveOptionalRootStandingDirection(tx, j, action, po.ID, false); err != nil {
		return err
	}

	if action.Type == "delegate_decision" {
		if _, err := tx.Exec("INSERT INTO po_decision_assignments(task_id) VALUES(?)", task); err != nil {
			return err
		}
		if err := workflowNotice(tx, action.Project, "assignment:"+task, "Root asked the project owner for a decision."); err != nil {
			return err
		}
		return s.enqueue(tx, po, action.Project, task, id, "assignment", action.Body)
	}
	if err := bindRootReplan(tx, j, task, action.Project, po.ID, action.ReplanFromTask); err != nil {
		return err
	}
	if err := workflowNotice(tx, action.Project, "assignment:"+task, "Root sent an executable assignment to the project owner."); err != nil {
		return err
	}
	if err = s.enqueue(tx, po, action.Project, task, id, "assignment", action.Body); err != nil {
		return err
	}
	if j.Request.LocalCandidateIntake {
		return s.bindLocalCandidateAssignment(tx, j, action.Project, task, po.ID, id)
	}
	grant, bound, err := readRootCleanHandoff(tx, j.Source)
	if err != nil {
		return err
	}
	if bound {
		return s.bindRootCleanHandoff(tx, j.Source, task, id, grant)
	}
	return s.rehomeIsolatedDirectAssignments(tx, action.Project)
}

func (s *Service) queueWorker(tx *sql.Tx, j job, po agent, action runtimeapi.Action) error {
	return s.queueWorkerWithSource(tx, j, po, action, newID(), nil)
}

func (s *Service) queueWorkerWithSource(tx *sql.Tx, j job, po agent, action runtimeapi.Action, id string, linkInputs func() error) error {
	if err := guardBacklogFallbackWork(tx, j, action); err != nil {
		return err
	}
	var workerID, prior string
	if strings.TrimSpace(action.Body) == "" {
		return fmt.Errorf("%w: worker assignment needs instructions", errWorkflow)
	}
	query := `SELECT id FROM agents WHERE project_id=? AND role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=agents.id)
		AND NOT EXISTS (SELECT 1 FROM one_shot_workers o WHERE o.agent_id=agents.id AND (o.child_task_id IS NULL OR o.child_task_id<>?))`
	args := []any{j.Project, j.Task}
	if action.Recipient != "" {
		query += " AND id=?"
		args = append(args, action.Recipient)
	}
	if err := tx.QueryRow(query+" ORDER BY id LIMIT 1", args...).Scan(&workerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: worker outside project", errWorkflow)
		}
		return err
	}
	if err := tx.QueryRow("SELECT status FROM tasks WHERE id=? AND project_id=? AND owner_id=?", j.Task, j.Project, po.ID).
		Scan(&prior); err != nil {
		return err
	}
	if prior != "assigned" && prior != "review" {
		return fmt.Errorf("%w: worker assignment outside assigned or review phase", errWorkflow)
	}
	if err := moveTask(tx, j, prior, "queued", po.ID, workerID); err != nil {
		return err
	}
	worker, err := getAgent(tx, workerID)
	if err != nil {
		return err
	}
	if err := addMessage(tx, id, po.ID, worker.ID, po.Role, action.Body, j.Project, j.Task); err != nil {
		return err
	}
	if linkInputs != nil {
		if err := linkInputs(); err != nil {
			return err
		}
	}
	if err := workflowNotice(tx, j.Project, "queue:"+j.ID, "The project owner queued work for a worker."); err != nil {
		return err
	}
	return s.enqueue(tx, worker, j.Project, j.Task, id, "work", action.Body)
}

func moveTask(tx *sql.Tx, j job, from, to, oldOwner, newOwner string) error {
	result, err := tx.Exec("UPDATE tasks SET status=?,owner_id=? WHERE id=? AND project_id=? AND status=? AND owner_id=?",
		to, newOwner, j.Task, j.Project, from, oldOwner)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: task owner or status changed", errWorkflow)
	}
	return nil
}

// postGroupAction records an authored project-room message without dispatching new work.
func postGroupAction(tx *sql.Tx, a agent, j job, action runtimeapi.Action) error {
	if (a.Role != "po" && a.Role != "worker") || j.Project == "" || a.Project != j.Project || action.Project != j.Project || (action.Recipient != "" && action.Recipient != groupPrefix+j.Project) || strings.TrimSpace(action.Body) == "" || len(action.Body) > 64*1024 {
		return fmt.Errorf("%w: group post outside project scope", errWorkflow)
	}
	var valid int
	if err := tx.QueryRow(`SELECT count(*) FROM agents a JOIN projects p ON p.id=a.project_id WHERE a.id=? AND a.project_id=? AND a.role=? AND (a.role='worker' OR (a.role='po' AND p.po_id=a.id))`, a.ID, j.Project, a.Role).Scan(&valid); err != nil {
		return err
	}
	if valid != 1 {
		return fmt.Errorf("%w: group author not a project member", errWorkflow)
	}
	id := newID()
	if err := addMessage(tx, id, a.ID, groupPrefix+j.Project, a.Role, action.Body, j.Project, ""); err != nil {
		return err
	}
	return attachGroupReply(tx, id, action.ReplyTo, j.Project)
}

func saveOptionalRootStandingDirection(tx *sql.Tx, j job, action runtimeapi.Action, po string, attachedContinuation bool) error {
	if direction := action.StandingGuidance; direction != nil {
		if _, err := tx.Exec("SAVEPOINT standing_annotation"); err != nil {
			return err
		}
		var annotationErr error
		if (action.Type == "create_project" && !direction.ProjectWide) ||
			((action.Type == "delegate" || action.Type == "fast_delegate") && !offeredStandingGuidanceProject(j.Request, action.Project)) {
			annotationErr = errInvalid
		} else {
			annotationErr = recordRootStandingDirection(tx, j, action.Project, po, direction.Texts, direction.Supersedes, direction.ProjectWide, attachedContinuation)
		}
		if annotationErr != nil {
			if !errors.Is(annotationErr, errWorkflow) && !errors.Is(annotationErr, errInvalid) && !errors.Is(annotationErr, errConflict) {
				return annotationErr
			}
			if _, err := tx.Exec("ROLLBACK TO standing_annotation"); err != nil {
				return err
			}
			if err := operatorRootNotice(tx, action.Project, "", "The project handoff was saved. Its optional standing guidance could not be saved in the selected scope."); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("RELEASE standing_annotation"); err != nil {
			return err
		}
	}
	return nil
}
