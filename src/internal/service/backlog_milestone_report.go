package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type backlogMilestoneFile struct {
	id, name string
	size     int
}

type backlogMilestoneScope struct {
	parent, issue, receipt string
	files                  []backlogMilestoneFile
}

// Bind an optional publication only to an exact stalled-slice review under
// the current original grant. A held parent is compatible with read-only
// publication, but its status, tasks and approvals do not change.
func readBacklogMilestone(tx *sql.Tx, review job) (backlogMilestoneScope, error) {
	var scope backlogMilestoneScope
	if review.Kind != "review" || review.Request.Role != "po" || review.Task == "" ||
		len(review.Request.ReviewBatch) != 0 {
		return scope, nil
	}
	receipt, err := stalledReviewReceiptSource(tx, review)
	if err != nil {
		return scope, err
	}
	err = tx.QueryRow(`SELECT parent.id,slice.issue_id,receipt.id
		FROM backlog_stall_preparation_rows slice
		JOIN backlog_snapshots saved ON saved.id=slice.snapshot_id AND saved.status='planning'
		JOIN authorized_root_backlog_intakes grant ON grant.origin_id=saved.grant_origin AND grant.project_id=saved.project_id AND grant.po_id=saved.po_id
		JOIN root_backlog_grants authority ON authority.origin_id=grant.origin_id AND authority.goal_revision=saved.goal_revision
		JOIN projects p ON p.id=saved.project_id AND p.po_id=saved.po_id AND p.stopped=0
		JOIN tasks parent ON parent.id=saved.parent_id AND parent.project_id=p.id AND parent.owner_id=p.po_id
		 AND parent.status IN ('assigned','blocked')
		JOIN po_work_items item ON item.parent_task_id=parent.id AND item.child_task_id=slice.child_id
		JOIN tasks child ON child.id=item.child_task_id AND child.project_id=p.id AND child.owner_id=p.po_id
		JOIN jobs planner ON planner.id=slice.job_id AND planner.kind='po_backlog_plan' AND planner.project_id=p.id
		 AND planner.agent_id=p.po_id AND planner.status='completed' AND COALESCE(planner.diagnostic,'')=''
		JOIN jobs work ON work.task_id=child.id AND work.kind='work' AND work.project_id=p.id
		 AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
		JOIN clean_workspace_jobs clean ON clean.job_id=work.id AND clean.project_id=p.id AND clean.agent_id=work.agent_id
		JOIN messages receipt ON receipt.id=? AND receipt.task_id=child.id AND receipt.project_id=p.id
		 AND receipt.sender=work.agent_id AND receipt.recipient=p.po_id AND receipt.role='worker'
		JOIN messages assignment ON assignment.id=work.source_id AND assignment.task_id=child.id
		 AND assignment.project_id=p.id AND assignment.sender=p.po_id AND assignment.recipient=work.agent_id
		 AND assignment.role='po' AND assignment.seq<receipt.seq
		WHERE child.id=? AND p.id=? AND p.po_id=?
		 AND ((SELECT count(*) FROM jobs prior WHERE prior.task_id=child.id AND prior.kind='work')=1
           OR EXISTS(SELECT 1 FROM stalled_receipt_revisions revision WHERE revision.work_job_id=work.id AND revision.result_receipt_id=receipt.id))
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id IN (child.id,parent.id))
		  OR (x.kind='agent' AND x.id IN (p.po_id,work.agent_id)) OR (x.kind='job' AND x.id IN (planner.id,work.id,?)))`,
		receipt, review.Task, review.Project, review.Agent, review.ID).Scan(&scope.parent, &scope.issue, &scope.receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return scope, nil
	}
	if err != nil {
		return scope, err
	}
	scope.files, err = querySlice(tx, `SELECT a.id,a.name,length(a.content) FROM attachments a
		JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
		WHERE a.message_id=? ORDER BY a.id`, func(r *sql.Rows) (backlogMilestoneFile, error) {
		var f backlogMilestoneFile
		e := r.Scan(&f.id, &f.name, &f.size)
		return f, e
	}, scope.receipt)
	return scope, err
}

func (scope backlogMilestoneScope) optIn() string {
	if scope.receipt == "" || len(scope.files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nOptional milestone delivery for this exact reviewed worker receipt. Leave the report recipient empty to keep it private. After accepting the result, set the report recipient to root only if you choose to send its report summary and every newly produced file listed here to Root for delivery to the operator. Name the bounded completed result honestly and distinguish the remaining saved backlog. This does not close the parent or request any decision. Exact newly produced files:")
	for _, f := range scope.files {
		fmt.Fprintf(&b, "\n- %s (%d bytes, attachment %s)", snapshotQuote(f.name, 240), f.size, f.id)
	}
	return b.String()
}

func (s *Service) publishBacklogMilestone(tx *sql.Tx, review job, actions []runtimeapi.Action) error {
	if review.Kind != "review" || !slices.ContainsFunc(actions, func(a runtimeapi.Action) bool {
		return a.Type == "report" && a.Recipient == root
	}) {
		return nil
	}
	scope, err := readBacklogMilestone(tx, review)
	if err != nil {
		return err
	}
	offer := scope.optIn()
	if offer == "" || !strings.HasSuffix(review.Request.Instructions, offer) {
		return nil
	}
	var accepted, summary string
	err = tx.QueryRow(`SELECT a.message_id,m.text FROM accepted_task_reports a
		JOIN messages m ON m.id=a.message_id AND m.task_id=a.task_id AND m.project_id=?
		 AND m.sender=? AND m.recipient=? AND m.role='po'
		WHERE a.task_id=? AND a.job_id=?
		AND NOT EXISTS(SELECT 1 FROM backlog_milestone_publications sent WHERE sent.child_report_id=a.message_id)`,
		review.Project, review.Agent, review.Agent, review.Task, review.ID).Scan(&accepted, &summary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var linked int
	err = tx.QueryRow(`SELECT count(*) FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id AND a.message_id=?
		WHERE l.message_id=?`, scope.receipt, accepted).Scan(&linked)
	if err != nil || linked != len(scope.files) {
		return err
	}
	po, err := getAgent(tx, review.Agent)
	if err != nil {
		return err
	}
	summary = scope.issue + " accepted preparation milestone. " + summary
	publication, err := outputMessage(tx, po, root, review, summary, nil)
	if err != nil {
		return err
	}
	for _, f := range scope.files {
		if _, err = tx.Exec("INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)", publication, f.id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO backlog_milestone_publications(message_id,child_report_id,review_job_id,worker_receipt_id,parent_id)
		VALUES(?,?,?,?,?)`, publication, accepted, review.ID, scope.receipt, scope.parent); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.enqueue(tx, manager, review.Project, review.Task, publication, "project_report", "")
}

func backlogMilestoneInstructions(tx *sql.Tx, source string) (string, error) {
	var summary string
	if err := tx.QueryRow("SELECT text FROM messages WHERE id=?", source).Scan(&summary); err != nil {
		return "", err
	}
	return localCandidatePublicationEvent(tx, source, summary)
}

func (s *Service) backlogMilestoneRequestCurrent(tx *sql.Tx, j job) error {
	req := j.Request
	if j.Agent != root || j.Kind != "project_report" || j.Project == "" || j.Task == "" ||
		req.ID != j.ID || req.AgentID != j.Agent || req.Role != "root" || req.Kind != j.Kind ||
		req.ProjectID != j.Project || req.TaskID != j.Task || req.ProjectReportDecisionRecorded ||
		req.Workspace != s.workspace("_root") || req.Scratch != "" || len(req.Context) != 0 {
		return workItemPlanning("the exact accepted backlog milestone request no longer matches")
	}
	bound, err := backlogMilestonePublication(tx, j.Source)
	if err != nil {
		return err
	}
	if !bound {
		return workItemPlanning("the exact accepted backlog milestone source is missing")
	}
	if err := verifyProjectReportSource(tx, j); err != nil {
		return err
	}
	instructions, err := backlogMilestoneInstructions(tx, j.Source)
	if err != nil {
		return err
	}
	if req.Instructions != instructions {
		return workItemPlanning("the exact accepted backlog milestone summary or file list changed")
	}
	return nil
}

func backlogMilestonePublication(tx *sql.Tx, id string) (bool, error) {
	var found bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM backlog_milestone_publications WHERE message_id=?)", id).Scan(&found)
	return found, err
}

func backlogMilestoneSourceCurrent(tx *sql.Tx, j job) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_milestone_publications sent
		JOIN accepted_task_reports accepted ON accepted.message_id=sent.child_report_id AND accepted.job_id=sent.review_job_id AND accepted.task_id=?
		JOIN jobs review ON review.id=sent.review_job_id AND review.task_id=accepted.task_id
		 AND review.project_id=? AND review.kind='review' AND COALESCE((SELECT old.source_id FROM backlog_stalled_review_recoveries recovery JOIN jobs old ON old.id=recovery.failed_job_id WHERE recovery.review_job_id=review.id),(SELECT e.receipt_id FROM receipt_evidence_requests e WHERE e.reassessment_job_id=review.id),review.source_id)=sent.worker_receipt_id
		 AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=accepted.task_id
		JOIN backlog_snapshots saved ON saved.id=slice.snapshot_id AND saved.parent_id=sent.parent_id
		JOIN projects p ON p.id=saved.project_id AND p.po_id=saved.po_id AND p.po_id=review.agent_id AND p.stopped=0
		JOIN authorized_root_backlog_intakes grant ON grant.origin_id=saved.grant_origin AND grant.project_id=p.id AND grant.po_id=p.po_id
		JOIN root_backlog_grants authority ON authority.origin_id=grant.origin_id AND authority.goal_revision=saved.goal_revision
		JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
		JOIN project_goal_revisions revision ON revision.project_id=p.id AND revision.revision=saved.goal_revision
		JOIN tasks parent ON parent.id=sent.parent_id AND parent.project_id=p.id AND parent.owner_id=p.po_id
		JOIN po_work_items item ON item.parent_task_id=parent.id AND item.child_task_id=accepted.task_id
		WHERE sent.message_id=?
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired retired
		   WHERE (retired.kind='task' AND retired.id IN (accepted.task_id,parent.id))
		    OR (retired.kind='job' AND retired.id=review.id)
		    OR (retired.kind='agent' AND retired.id=p.po_id))
		 AND EXISTS(SELECT 1 FROM message_attachments WHERE message_id=sent.message_id)
		 AND NOT EXISTS(SELECT l.attachment_id FROM message_attachments l WHERE l.message_id=sent.message_id
		   EXCEPT SELECT l.attachment_id FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id AND a.message_id=sent.worker_receipt_id WHERE l.message_id=accepted.message_id)
		 AND NOT EXISTS(SELECT l.attachment_id FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id AND a.message_id=sent.worker_receipt_id WHERE l.message_id=accepted.message_id
		   EXCEPT SELECT l.attachment_id FROM message_attachments l WHERE l.message_id=sent.message_id)
	)`, j.Task, j.Project, j.Source).Scan(&current)
	return current, err
}

// The saved snapshot owns continuation for a stalled preparation. A PO may
// accept the exact deliverable privately and optionally post ordinary
// progress without needing a separate assignment or publishing its files.
func finishAcceptedBacklogSlice(tx *sql.Tx, j job, po agent, result runtimeapi.Result) (bool, error) {
	if j.Kind != "review" || len(result.Actions) == 0 || result.Actions[0].Type != "accept_result" ||
		len(result.Actions) > 2 || len(result.Actions) == 2 && result.Actions[1].Type != "report_progress" {
		return false, nil
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, job{Kind: "work", Task: j.Task})
	if !bound || err != nil {
		return bound, err
	}
	scope, err := readBacklogMilestone(tx, j)
	if err != nil {
		return true, err
	}
	if !current || scope.receipt == "" {
		return true, workItemPlanning("the exact accepted backlog preparation receipt or its saved authority changed")
	}
	if len(result.Attachments) != 0 {
		return true, workItemPlanning("private backlog acceptance retains the original receipt files without new uploads")
	}
	body := strings.TrimSpace(result.Text)
	if len(result.Actions) == 2 {
		body = strings.TrimSpace(result.Actions[1].Body)
	}
	if body == "" {
		body = "Accepted the worker's original preparation receipt."
	}
	if err := moveTask(tx, j, "accepted", "completed", po.ID, po.ID); err != nil {
		return true, err
	}
	report, err := recordAcceptedTaskReport(tx, po, j, po.ID, body, nil)
	if err != nil {
		return true, err
	}
	return true, shareTaskAttachments(tx, scope.receipt, report)
}
