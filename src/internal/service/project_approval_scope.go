package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const directApprovalStart = `EXISTS(SELECT 1 FROM approvals decision WHERE decision.task_id=`
const directApprovalMiddle = ` AND (decision.status='pending' OR (decision.status IN ('denied','approved') AND EXISTS(
	SELECT 1 FROM project_approval_subjects subject JOIN jobs affected ON affected.task_id=subject.child_id
	WHERE subject.approval_id=decision.id AND (decision.status='denied' OR (
		EXISTS(SELECT 1 FROM project_approval_answers answer WHERE answer.approval_id=decision.id)
		AND NOT EXISTS(SELECT 1 FROM project_approval_assessments assessment WHERE assessment.approval_id=decision.id
			AND assessment.child_id=subject.child_id AND assessment.decision IN ('retain_original','revise_within_grant'))))
	AND affected.id=`
const directApprovalAfterDenied = `))) AND NOT EXISTS(
	SELECT 1 FROM project_approval_work_permissions permit
	JOIN jobs permitted ON permitted.id=permit.job_id AND permitted.task_id=permit.child_id
		AND permitted.agent_id=permit.worker_id AND permitted.source_id=permit.source_id AND permitted.kind='work'
	WHERE permit.approval_id=decision.id AND (
		permit.origin='scoped_po' OR EXISTS(SELECT 1 FROM project_tracked_issue_work tracked
			WHERE tracked.child_task_id=permitted.task_id AND tracked.project_id=permitted.project_id
			AND tracked.source=permit.issue_source AND tracked.issue_id=permit.issue_id AND tracked.work_role=permit.issue_role)
		OR (permit.issue_id='' AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work tracked WHERE tracked.child_task_id=permitted.task_id))
	) AND permitted.id=`
const directApprovalEnd = ` AND NOT EXISTS(SELECT 1 FROM project_approval_subjects subject
		WHERE subject.approval_id=decision.id AND subject.child_id=permitted.task_id)))`

const childPendingApproval = directApprovalStart + "c.parent_task_id" + directApprovalMiddle + "j.id" + directApprovalAfterDenied + "j.id" + directApprovalEnd
const earlierChildPendingApproval = directApprovalStart + "dc.parent_task_id" + directApprovalMiddle + "lane.id" + directApprovalAfterDenied + "lane.id" + directApprovalEnd
const directAuthorityApproval = directApprovalStart + "t.id" + directApprovalMiddle + "?" + directApprovalAfterDenied + "?" + directApprovalEnd

const childApprovalStart = `EXISTS(SELECT 1 FROM approvals a WHERE a.status='pending' AND a.task_id=`
const childHoldStart = `EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id=`
const directChildApproval = childApprovalStart + "c.child_task_id)"
const directChildLocalGate = "(" + directChildApproval + " OR " + childHoldStart + "c.child_task_id))"
const earlierDirectChildLocalGate = "(" + childApprovalStart + "dc.child_task_id) OR " + childHoldStart + "dc.child_task_id))"

type projectApprovalWork struct {
	job, child, worker, source string
	issue                      trackedIssueRole
}

// Scope changes do not create work. Only independently queued original
// direct-authority jobs with stable message custody are candidates.
const projectApprovalCandidates = `
	SELECT w.id,t.id,w.agent_id,w.source_id FROM direct_root_children child
	JOIN po_work_items i ON i.child_task_id=child.child_task_id AND i.parent_task_id=child.parent_task_id
	JOIN jobs w ON w.id=child.job_id AND w.task_id=child.child_task_id AND w.kind='work' AND w.status='pending'
		AND w.result IS NULL AND COALESCE(w.diagnostic,'')=''
	JOIN tasks t ON t.id=w.task_id AND t.project_id=w.project_id AND t.owner_id=w.agent_id AND t.status='queued'
	JOIN direct_root_assignments d ON d.task_id=child.parent_task_id AND d.project_id=w.project_id
	JOIN projects p ON p.id=d.project_id AND p.po_id=d.po_id AND p.stopped=0
	JOIN tasks parent ON parent.id=d.task_id AND parent.project_id=p.id AND parent.owner_id=p.po_id AND parent.status='assigned'
	JOIN agents worker ON worker.id=w.agent_id AND worker.project_id=w.project_id AND worker.role='worker'
	JOIN messages input ON input.id=w.source_id AND input.task_id=t.id AND input.project_id=p.id
		AND input.sender=d.po_id AND input.recipient=w.agent_id AND input.role='po'
	WHERE d.task_id=? AND d.project_id=? AND d.po_id=?
	AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
	AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
	AND NOT EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=w.id)
	AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>w.id AND other.kind='work')
	AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (t.id,d.task_id) AND h.status='active')
	AND NOT EXISTS(SELECT 1 FROM approvals card WHERE card.task_id=t.id AND card.status='pending')
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='job' AND r.id IN (w.id,d.root_job_id))
		OR (r.kind='agent' AND r.id IN (w.agent_id,d.po_id)) OR (r.kind='task' AND r.id IN (t.id,d.task_id)))`

func scanProjectApprovalWork(row *sql.Rows) (projectApprovalWork, error) {
	var v projectApprovalWork
	err := row.Scan(&v.job, &v.child, &v.worker, &v.source)
	return v, err
}

func projectApprovalOffer(tx *sql.Tx, req *runtimeapi.Request) (string, error) {
	if !runtimeapi.ScopedProjectDecisionAllowed(*req) {
		return "", nil
	}
	work, err := querySlice(tx, projectApprovalCandidates+` ORDER BY w.rowid LIMIT 33`, scanProjectApprovalWork,
		req.TaskID, req.ProjectID, req.AgentID)
	if err != nil || len(work) == 0 || len(work) > 32 {
		return "", err
	}
	var text strings.Builder
	text.WriteString("\n\nExact queued children eligible for scoped product decisions:\n")
	for _, v := range work {
		var title string
		if err = tx.QueryRow("SELECT title FROM tasks WHERE id=?", v.child).Scan(&title); err != nil {
			return "", err
		}
		req.ProjectApprovalSubjects = append(req.ProjectApprovalSubjects, v.child)
		fmt.Fprintf(&text, "Child %s: %s\n", v.child, snapshotQuote(title, 160))
	}
	return text.String(), nil
}

func insertProjectApprovalPermit(tx *sql.Tx, id string, work projectApprovalWork, origin, note string) error {
	_, err := tx.Exec(`INSERT INTO project_approval_work_permissions
	 (approval_id,job_id,child_id,worker_id,source_id,origin,note,issue_source,issue_id,issue_role)
	 VALUES(?,?,?,?,?,?,?,?,?,?)`, id, work.job, work.child, work.worker, work.source, origin, note,
		work.issue.source, work.issue.issue, work.issue.role)
	return err
}

func (s *Service) recordProjectApprovalSubjects(tx *sql.Tx, j job, approval string, children []string) error {
	if !runtimeapi.ScopedProjectDecisionAllowed(j.Request) || len(children) > 32 {
		return workItemPlanning("scoped project decision requires a current PO planning turn and up to 32 affected child IDs")
	}
	work, err := querySlice(tx, projectApprovalCandidates+` ORDER BY w.rowid LIMIT 129`, scanProjectApprovalWork, j.Task, j.Project, j.Agent)
	if err != nil {
		return err
	}
	if len(work) > 128 {
		return workItemPlanning("too many queued children to freeze exact decision scope")
	}
	known := make(map[string]bool, len(work))
	for _, v := range work {
		known[v.child] = true
	}
	subjects := make(map[string]bool, len(children))
	for _, id := range children {
		if !clientID.MatchString(id) || !known[id] || !slices.Contains(j.Request.ProjectApprovalSubjects, id) || subjects[id] {
			return workItemPlanning("affected children must be distinct exact untouched children of this assignment")
		}
		subjects[id] = true
		if _, err = tx.Exec(`INSERT INTO project_approval_subjects(approval_id,child_id) VALUES(?,?)`, approval, id); err != nil {
			return err
		}
	}
	for _, v := range work {
		if subjects[v.child] || !slices.Contains(j.Request.ProjectApprovalSubjects, v.child) {
			continue
		}
		var overlaps bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_tracked_issue_work sibling
			JOIN project_tracked_issue_work affected ON affected.project_id=sibling.project_id
				AND affected.source=sibling.source AND affected.issue_id=sibling.issue_id
			JOIN project_approval_subjects subject ON subject.child_id=affected.child_task_id AND subject.approval_id=?
			WHERE sibling.child_task_id=?)`, approval, v.child).Scan(&overlaps)
		if err != nil {
			return err
		}
		if overlaps {
			continue
		}
		if err = insertProjectApprovalPermit(tx, approval, v, "scoped_po", ""); err != nil {
			return err
		}
	}
	return workflowNotice(tx, j.Project, "scoped-project-approval:"+approval,
		fmt.Sprintf("The project owner requested a decision on %d exact queued children. Existing independent work keeps its original authority and eligibility checks.", len(subjects)))
}

// The ordinary local operator HTTP surface is the authority boundary for a
// legacy exception. No PO or model result can use this operation.
func (s *Service) allowPendingApprovalWork(w http.ResponseWriter, r *http.Request) {
	approval := r.PathValue("id")
	var body struct {
		Job         string `json:"job_id"`
		Child       string `json:"child_id"`
		Worker      string `json:"worker_id"`
		Source      string `json:"source_id"`
		Note        string `json:"note"`
		IssueSource string `json:"issue_source"`
		IssueID     string `json:"issue_id"`
		IssueRole   string `json:"issue_role"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	body.Note = strings.TrimSpace(body.Note)
	if !clientID.MatchString(approval) || !clientID.MatchString(body.Job) || !clientID.MatchString(body.Child) ||
		!clientID.MatchString(body.Worker) || !clientID.MatchString(body.Source) || body.Note == "" || len(body.Note) > 4096 {
		httpFailure(w, errInvalid)
		return
	}
	err := s.writeCurrentRow("approval", approval, func(tx *sql.Tx) error {
		var origin, note, child, worker, source string
		var issue trackedIssueRole
		e := tx.QueryRow(`SELECT origin,note,child_id,worker_id,source_id,issue_source,issue_id,issue_role FROM project_approval_work_permissions WHERE approval_id=? AND job_id=?`,
			approval, body.Job).Scan(&origin, &note, &child, &worker, &source, &issue.source, &issue.issue, &issue.role)
		if e == nil {
			if origin == "operator_exception" && note == body.Note && child == body.Child && worker == body.Worker && source == body.Source &&
				issue == (trackedIssueRole{body.IssueSource, body.IssueID, body.IssueRole}) {
				return nil
			}
			return errConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var parent, project, po string
		var delivered int64
		e = tx.QueryRow(`SELECT a.task_id,a.project_id,a.requested_by,m.seq
			FROM approvals a JOIN projects p ON p.id=a.project_id AND p.po_id=a.requested_by
			JOIN approval_deliveries delivery ON delivery.approval_id=a.id
			JOIN messages m ON m.id=delivery.message_id
			WHERE a.id=? AND a.status='pending'
			AND m.sender='root' AND m.recipient='operator' AND m.role='root' AND m.room_id='dm:operator:root'
			AND m.task_id=a.task_id AND m.project_id=a.project_id
			AND NOT EXISTS(SELECT 1 FROM root_hold_approvals h WHERE h.approval_id=a.id)
			AND NOT EXISTS(SELECT 1 FROM local_hold_operator_approvals h WHERE h.approval_id=a.id)
			AND NOT EXISTS(SELECT 1 FROM po_plan_row_decisions r WHERE r.approval_id=a.id)
			AND NOT EXISTS(SELECT 1 FROM project_approval_subjects subject WHERE subject.approval_id=a.id)`,
			approval).Scan(&parent, &project, &po, &delivered)
		if errors.Is(e, sql.ErrNoRows) {
			return fmt.Errorf("%w: approval is not a pending legacy PO card", errConflict)
		}
		if e != nil {
			return e
		}
		works, e := querySlice(tx, projectApprovalCandidates+` AND w.id=? AND t.id=? AND w.agent_id=? AND input.id=? AND input.seq<?`,
			scanProjectApprovalWork, parent, project, po, body.Job, body.Child, body.Worker, body.Source, delivered)
		if e != nil {
			return e
		}
		if len(works) != 1 {
			return fmt.Errorf("%w: exact preexisting independent dispatch is unavailable", errConflict)
		}
		issues, e := querySlice(tx, `SELECT source,issue_id,work_role FROM project_tracked_issue_work WHERE project_id=? AND child_task_id=?`,
			func(row *sql.Rows) (trackedIssueRole, error) {
				var v trackedIssueRole
				err := row.Scan(&v.source, &v.issue, &v.role)
				return v, err
			}, project, body.Child)
		if e != nil {
			return e
		}
		binding := trackedIssueRole{body.IssueSource, body.IssueID, body.IssueRole}
		if len(issues) > 1 || len(issues) == 1 && issues[0] != binding || len(issues) == 0 && binding != (trackedIssueRole{}) {
			return fmt.Errorf("%w: exact persisted tracked issue binding is required", errConflict)
		}
		works[0].issue = binding
		if e = insertProjectApprovalPermit(tx, approval, works[0], "operator_exception", body.Note); e != nil {
			return e
		}
		return workflowNotice(tx, project, "operator-approval-work:"+approval+":"+body.Job,
			fmt.Sprintf("The operator allowed existing work item %s to continue under its original authority. Decision %s remains pending.", body.Child, approval))
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	w.WriteHeader(http.StatusAccepted)
}
