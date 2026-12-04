package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const retainedCheckoutSchema = `
CREATE TABLE IF NOT EXISTS retained_checkout_intents (
 approval_id TEXT PRIMARY KEY REFERENCES project_report_decisions(approval_id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 goal_revision TEXT NOT NULL,
 worker_id TEXT NOT NULL REFERENCES agents(id),
 source_job_id TEXT NOT NULL REFERENCES jobs(id),
 accepted_report_id TEXT NOT NULL REFERENCES accepted_task_reports(message_id),
 relative_path TEXT NOT NULL,
 path TEXT NOT NULL,
 identity TEXT NOT NULL,
 manifest_path TEXT NOT NULL,
 manifest_sha256 TEXT NOT NULL,
 work_job_id TEXT UNIQUE REFERENCES jobs(id),
 failure TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS retained_checkout_source ON retained_checkout_intents(source_job_id);
`

type retainedCheckoutIntent struct {
	approval, project, po, revision string
	scope                           runtimeapi.RetainedCheckoutScope
	evidence                        retainedCheckoutEvidence
	work, failure                   string
}

func loadRetainedCheckout(tx *sql.Tx, where, key string) (retainedCheckoutIntent, error) {
	var i retainedCheckoutIntent
	err := tx.QueryRow(`SELECT approval_id,project_id,po_id,goal_revision,worker_id,source_job_id,accepted_report_id,relative_path,
  path,identity,manifest_path,manifest_sha256,COALESCE(work_job_id,''),failure FROM retained_checkout_intents WHERE `+where+`=?`, key).
		Scan(&i.approval, &i.project, &i.po, &i.revision, &i.scope.Worker, &i.scope.SourceJob, &i.scope.AcceptedReport, &i.scope.RelativePath,
			&i.evidence.Path, &i.evidence.Identity, &i.evidence.ManifestPath, &i.evidence.ManifestSHA256, &i.work, &i.failure)
	return i, err
}

func (s *Service) freezeRetainedCheckout(tx *sql.Tx, approval, project, po, parent string, scope runtimeapi.RetainedCheckoutScope) error {
	if !runtimeapi.RetainedCheckoutHostSupported {
		return workItemPlanning("retained checkout operations are available on macOS only")
	}
	if !continuationID.MatchString(scope.Worker) || !continuationID.MatchString(scope.SourceJob) || !continuationID.MatchString(scope.AcceptedReport) || len(scope.RelativePath) > 1024 {
		return workItemPlanning("retained checkout needs an exact source job, accepted report, worker and relative checkout path")
	}
	var revision string
	err := tx.QueryRow(`SELECT rev.revision FROM projects p
  JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
  JOIN project_goal_revisions rev ON rev.project_id=p.id
  JOIN jobs work ON work.id=? AND work.project_id=p.id AND work.agent_id=?
  JOIN po_work_items item ON item.child_task_id=work.task_id AND item.parent_task_id=?
  JOIN accepted_task_reports accepted ON accepted.task_id=work.task_id AND accepted.message_id=?
  WHERE p.id=? AND p.po_id=? AND p.stopped=0`, scope.SourceJob, scope.Worker, parent, scope.AcceptedReport, project, po).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("retained checkout source is outside the exact accepted project report")
	}
	if err != nil {
		return err
	}
	pinned, err := acceptedFeedbackReportRevision(tx, project, po, scope.AcceptedReport)
	if err != nil {
		return err
	}
	if pinned != revision {
		return workItemPlanning("retained checkout source is outside the active goal revision")
	}
	evidence, err := s.retainedCheckoutSource(tx, project, po, scope.Worker, scope.SourceJob, scope.AcceptedReport, scope.RelativePath)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO retained_checkout_intents(approval_id,project_id,po_id,goal_revision,worker_id,source_job_id,
 accepted_report_id,relative_path,path,identity,manifest_path,manifest_sha256) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		approval, project, po, revision, scope.Worker, scope.SourceJob, scope.AcceptedReport, scope.RelativePath,
		evidence.Path, evidence.Identity, evidence.ManifestPath, evidence.ManifestSHA256)
	return err
}

// The decision is authoritative independently of whether storage or the worker
// is still ready. A blocked launch rolls back every new task/job and preserves
// the original approved decision.
func (s *Service) activateRetainedCheckout(tx *sql.Tx, approval string) (bool, error) {
	i, err := loadRetainedCheckout(tx, "approval_id", approval)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || i.work != "" || i.failure != "" {
		return true, err
	}
	var approved bool
	if err = tx.QueryRow("SELECT status='approved' FROM approvals WHERE id=?", approval).Scan(&approved); err != nil || !approved {
		return true, err
	}
	if _, err = tx.Exec("SAVEPOINT retained_checkout_launch"); err != nil {
		return true, err
	}
	err = s.queueRetainedCheckout(tx, i)
	if err != nil {
		if _, rollbackErr := tx.Exec("ROLLBACK TO retained_checkout_launch"); rollbackErr != nil {
			return true, rollbackErr
		}
		if !errors.Is(err, errWorkflow) && !errors.Is(err, errConflict) {
			return true, err
		}
		if _, e := tx.Exec("UPDATE retained_checkout_intents SET failure=? WHERE approval_id=?", err.Error(), approval); e != nil {
			return true, e
		}
		if e := operatorRootNotice(tx, i.project, "", "The checkout approval was recorded. No work started. "+err.Error()); e != nil {
			return true, e
		}
	}
	_, err = tx.Exec("RELEASE retained_checkout_launch")
	return true, err
}

func (s *Service) retainedCheckoutCurrent(tx *sql.Tx, i retainedCheckoutIntent) (decision, title, brief string, err error) {
	err = tx.QueryRow(`SELECT m.id,a.title,m.text FROM approvals a JOIN project_report_decisions d ON d.approval_id=a.id
 JOIN messages m ON m.id=d.decision_message_id AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root'
 JOIN messages report ON report.id=d.report_message_id AND report.project_id=? AND report.sender=? AND report.recipient='root' AND report.role='po'
 JOIN projects p ON p.id=report.project_id AND p.po_id=report.sender AND p.stopped=0
 JOIN agents owner ON owner.id=p.po_id AND owner.role='po' AND owner.project_id=p.id
 JOIN agents worker ON worker.id=? AND worker.project_id=p.id AND worker.role='worker'
 JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
 JOIN project_goal_revisions rev ON rev.project_id=p.id AND rev.revision=?
 JOIN jobs old ON old.id=? AND old.agent_id=worker.id AND old.project_id=p.id AND old.kind='work' AND old.status='completed' AND COALESCE(old.diagnostic,'')=''
 JOIN tasks child ON child.id=old.task_id AND child.status='completed' AND child.owner_id=owner.id
 JOIN accepted_task_reports accepted ON accepted.task_id=child.id AND accepted.message_id=?
 JOIN po_work_items item ON item.child_task_id=child.id AND item.parent_task_id=report.task_id
 JOIN tasks parent ON parent.id=item.parent_task_id AND parent.status='completed' AND parent.owner_id=owner.id
 WHERE a.id=? AND a.requested_by='root' AND a.status='approved'
  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id IN (parent.id,child.id))
  AND NOT EXISTS(SELECT 1 FROM approvals t WHERE t.status='pending' AND t.task_id IN (parent.id,child.id))
  AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='agent' AND x.id IN (owner.id,worker.id))
   OR (x.kind='task' AND x.id IN (parent.id,child.id)) OR (x.kind='job' AND x.id=old.id))
  AND NOT EXISTS(SELECT 1 FROM agent_model_providers setting WHERE setting.agent_id=worker.id)
  AND NOT EXISTS(SELECT 1 FROM jobs w WHERE w.id<>? AND w.agent_id=worker.id AND w.kind='work'
   AND w.status IN ('pending','submitted','running','uncertain'))
  AND NOT EXISTS(SELECT 1 FROM retained_checkout_intents l JOIN jobs w ON w.id=l.work_job_id
   WHERE l.approval_id<>a.id AND (l.source_job_id=old.id OR l.path=?) AND w.status IN ('pending','submitted','running','uncertain'))`,
		i.project, i.po, i.scope.Worker, i.revision, i.scope.SourceJob, i.scope.AcceptedReport, i.approval, i.work, i.evidence.Path).Scan(&decision, &title, &brief)
	if errors.Is(err, sql.ErrNoRows) {
		err = workItemPlanning("the approved report, goal, worker or exclusive checkout is no longer available")
	}
	return
}

func (s *Service) queueRetainedCheckout(tx *sql.Tx, i retainedCheckoutIntent) error {
	if !runtimeapi.RetainedCheckoutHostSupported {
		return workItemPlanning("retained checkout operations are available on macOS only")
	}
	decision, title, brief, err := s.retainedCheckoutCurrent(tx, i)
	if err != nil {
		return err
	}
	if err = s.retainedCheckoutIdentity(i.evidence.Path, i.evidence.Identity); err != nil {
		return workItemPlanning("the approved checkout directory identity changed")
	}
	po, err := getAgent(tx, i.po)
	if err != nil {
		return err
	}
	parent := newID()
	if _, err = tx.Exec("INSERT INTO tasks VALUES(?,?,?,'assigned',?)", parent, i.project, title, po.ID); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO task_origins VALUES(?,?)", parent, decision); err != nil {
		return err
	}
	if err = addMessage(tx, newID(), root, po.ID, "root", brief, i.project, parent); err != nil {
		return err
	}
	if err = workflowNotice(tx, i.project, "assignment:"+parent, "Root sent the approved checkout operation to the project owner."); err != nil {
		return err
	}
	// The submitting PO already selected the exact single worker and work. No
	// additional model turn can expand or substitute the frozen instructions.
	assignment := job{Task: parent, Project: i.project, Agent: po.ID}
	action := runtimeapi.Action{Type: "queue_work_item", Project: i.project, Recipient: i.scope.Worker, Title: title, Body: brief}
	if err = s.queuePOWorkItem(tx, assignment, po, action); err != nil {
		return err
	}
	workerJob, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE task_id=(SELECT child_task_id FROM po_work_items WHERE parent_task_id=?) AND kind='work'", parent))
	if err != nil {
		return err
	}
	if err = workerJob.decodeRequest(); err != nil {
		return err
	}
	req := workerJob.Request
	req.Workspace = i.evidence.Path
	req.Scratch = ""
	req.RetainedCheckoutWork = true
	req.RetainedCheckoutIdentity = i.evidence.Identity
	// Exclude the ordinary persistent workspace prompt and context. Only the
	// exact approval, selected directory and result constraints are needed.
	req.Context = []runtimeapi.Message{{ID: decision, Sender: operator, Role: "operator", Text: brief}}
	req.Instructions = "Complete only the one approved operation in the leased checkout. Read the recorded decision. Keep all project writes and outputs in the leased directory. Do not fetch, sign, publish, request escalation, or write elsewhere. If the operation requires a permission or resource outside this scope, stop and report the concrete prerequisite. Return a factual text receipt with the local output path and verification. Do not attach files or move them out of the checkout."
	if _, err = tx.Exec("DELETE FROM persistent_workspace_jobs WHERE job_id=?", workerJob.ID); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM project_workspace_jobs WHERE job_id=?", workerJob.ID); err != nil {
		return err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", raw, workerJob.ID); err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE retained_checkout_intents SET work_job_id=? WHERE approval_id=? AND work_job_id IS NULL", workerJob.ID, i.approval)
	return err
}

func (s *Service) verifyRetainedCheckout(tx *sql.Tx, j job, full bool) error {
	i, err := loadRetainedCheckout(tx, "work_job_id", j.ID)
	if errors.Is(err, sql.ErrNoRows) && !j.Request.RetainedCheckoutWork {
		return nil
	}
	if err != nil {
		return err
	}
	if !j.Request.RetainedCheckoutWork || j.Kind != "work" || j.Project != i.project || j.Agent != i.scope.Worker ||
		j.Request.Workspace != i.evidence.Path || j.Request.RetainedCheckoutIdentity != i.evidence.Identity || j.Request.Scratch != "" {
		return workItemPlanning("the retained checkout worker lease does not match the request")
	}
	var scoped bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs work JOIN tasks child ON child.id=work.task_id
  JOIN po_work_items item ON item.child_task_id=child.id JOIN tasks parent ON parent.id=item.parent_task_id
  WHERE work.id=? AND work.task_id=? AND child.project_id=? AND parent.owner_id=? AND child.owner_id IN (parent.owner_id,work.agent_id)
   AND parent.project_id=child.project_id AND parent.status='assigned'
   AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id IN (parent.id,child.id))
   AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.status='pending' AND a.task_id IN (parent.id,child.id)))`,
		j.ID, j.Task, i.project, i.po).Scan(&scoped); err != nil {
		return err
	}
	if !scoped {
		return workItemPlanning("the exact retained checkout assignment is no longer available")
	}

	if _, _, _, err = s.retainedCheckoutCurrent(tx, i); err != nil {
		return err
	}
	if err = s.retainedCheckoutIdentity(i.evidence.Path, i.evidence.Identity); err != nil {
		return workItemPlanning("the retained checkout directory identity changed")
	}
	if full {
		evidence, e := s.retainedCheckoutSource(tx, i.project, i.po, i.scope.Worker, i.scope.SourceJob, i.scope.AcceptedReport, i.scope.RelativePath)
		if e != nil {
			return e
		}
		if evidence != i.evidence {
			return workItemPlanning("the retained checkout proof changed")
		}
	}
	return nil
}

// Associates one already approved legacy report decision with an explicit
// verified scope. No approval status, answer or note is written by this path.
func (s *Service) associateLegacyRetainedCheckout(w http.ResponseWriter, r *http.Request) {
	if !runtimeapi.RetainedCheckoutHostSupported {
		httpFailure(w, fmt.Errorf("%w: retained checkout operations are available on macOS only", errConflict))
		return
	}
	approval := r.PathValue("id")
	var input struct {
		Decision           string                           `json:"decision_message_id"`
		Delivery           string                           `json:"report_delivery_id"`
		ApprovalBodySHA256 string                           `json:"approval_body_sha256"`
		Scope              runtimeapi.RetainedCheckoutScope `json:"retained_checkout"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	var work, failure string
	err := s.write(func(tx *sql.Tx) error {
		var project, po, parent, body string
		err := tx.QueryRow(`SELECT m.project_id,m.sender,m.task_id,a.body FROM approvals a
   JOIN project_report_decisions d ON d.approval_id=a.id
   JOIN legacy_report_decision_links link ON link.approval_id=a.id
   JOIN messages association ON association.id=link.operator_source_id AND association.sender='operator' AND association.recipient='root'
    AND association.role='operator' AND association.room_id='dm:operator:root'
   JOIN detached_root_decision_receipts answer ON answer.approval_id=a.id AND answer.decision_message_id=d.decision_message_id
   JOIN messages m ON m.id=d.report_message_id AND m.role='po' AND m.recipient='root'
   WHERE a.id=? AND a.status='approved' AND a.requested_by='root' AND a.project_id IS NULL AND a.task_id IS NULL
   AND d.decision_message_id=? AND link.report_delivery_id=?`, approval, input.Decision, input.Delivery).Scan(&project, &po, &parent, &body)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && fmt.Sprintf("%x", sha256.Sum256([]byte(body))) != input.ApprovalBodySHA256) {
			return fmt.Errorf("%w: exact approved legacy decision unavailable", errConflict)
		}
		if err != nil {
			return err
		}
		existing, err := loadRetainedCheckout(tx, "approval_id", approval)
		if err == nil {
			if existing.scope != input.Scope {
				return fmt.Errorf("%w: checkout scope already frozen", errConflict)
			}
		} else if errors.Is(err, sql.ErrNoRows) {
			if err = s.freezeRetainedCheckout(tx, approval, project, po, parent, input.Scope); err != nil {
				return err
			}
		} else {
			return err
		}
		if _, err = s.activateRetainedCheckout(tx, approval); err != nil {
			return err
		}
		i, err := loadRetainedCheckout(tx, "approval_id", approval)
		work, failure = i.work, i.failure
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	status := http.StatusAccepted
	if strings.TrimSpace(failure) != "" {
		status = http.StatusConflict
	}
	respond(w, status, map[string]string{"id": approval, "worker_job_id": work, "reason": failure})
}

func retainedCheckoutProposalTurn(kind string) bool {
	return kind == "assignment" || kind == "po_continue" || kind == "po_followup"
}

func offerRetainedCheckoutProposal(tx *sql.Tx, req *runtimeapi.Request) error {
	if !runtimeapi.RetainedCheckoutHostSupported {
		req.RetainedCheckoutApproval = false
		return nil
	}
	return tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items item
  JOIN accepted_task_reports accepted ON accepted.task_id=item.child_task_id
  JOIN message_attachments link ON link.message_id=accepted.message_id
  JOIN attachments file ON file.id=link.attachment_id AND file.name='retained-checkout.tsv'
  JOIN jobs work ON work.task_id=item.child_task_id AND work.kind='work' AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
  JOIN clean_workspace_jobs clean ON clean.job_id=work.id
  WHERE item.parent_task_id=? AND work.project_id=?)`,
		req.TaskID, req.ProjectID).Scan(&req.RetainedCheckoutApproval)
}

type retainedCheckoutStartBlocked struct{ cause error }

func (e *retainedCheckoutStartBlocked) Error() string {
	return "Retained checkout did not start. " + e.cause.Error()
}

// An already approved lease is also the authority for one isolated review of
// the exact worker receipt. It cannot grant an independent planning turn.
func (s *Service) retainedCheckoutReviewAllowed(tx *sql.Tx, j job, work string) (bool, error) {
	i, err := loadRetainedCheckout(tx, "work_job_id", work)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || j.Agent != i.po || j.Project != i.project {
		return false, err
	}
	_, _, _, err = s.retainedCheckoutCurrent(tx, i)
	if errors.Is(err, errWorkflow) {
		return false, nil
	}
	return err == nil, err
}

func validateRetainedCheckoutReview(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	var bound bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM retained_checkout_intents i JOIN jobs work ON work.id=i.work_job_id WHERE work.task_id=? AND i.project_id=?)`, j.Task, j.Project).Scan(&bound); err != nil || !bound {
		return err
	}
	if len(files) != 0 || len(result.Attachments) != 0 || len(result.Actions) != 2 || result.Actions[0].Type != "accept_result" || result.Actions[1].Type != "report" {
		return workItemPlanning("an approved retained checkout review can only accept and report on its exact text receipt")
	}
	return nil
}

// The PO already chose the only work before approval. Close the fresh parent
// when that same PO reviews the child, without asking another planning turn to
// synthesize an assignment receipt or replenish this finite scope.
func (s *Service) finishRetainedCheckoutParent(tx *sql.Tx, j job, parent string) (bool, error) {
	var childStatus, po string
	err := tx.QueryRow(`SELECT child.status,i.po_id FROM retained_checkout_intents i JOIN jobs work ON work.id=i.work_job_id
 JOIN tasks child ON child.id=work.task_id JOIN po_work_items item ON item.child_task_id=child.id AND item.parent_task_id=?
 WHERE child.id=? AND child.project_id=?`, parent, j.Task, j.Project).Scan(&childStatus, &po)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if childStatus != "completed" && childStatus != "blocked" {
		return true, nil
	}
	outcome := "The approved checkout operation is blocked. See the exact work item's diagnostic."
	if childStatus == "completed" {
		err = tx.QueryRow(`SELECT m.text FROM accepted_task_reports accepted JOIN messages m ON m.id=accepted.message_id
   WHERE accepted.task_id=? AND m.sender=? AND m.role='po' AND m.project_id=?`, j.Task, po, j.Project).Scan(&outcome)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return true, err
		}
	}
	changed, err := tx.Exec("UPDATE tasks SET status=? WHERE id=? AND project_id=? AND owner_id=? AND status='assigned'", childStatus, parent, j.Project, po)
	if err != nil {
		return true, err
	}
	count, err := changed.RowsAffected()
	if err != nil || count != 1 {
		return true, err
	}
	return true, operatorRootNotice(tx, j.Project, parent, outcome)
}
