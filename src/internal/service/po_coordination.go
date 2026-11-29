package service

import (
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type coordinationRequestError struct{ cause error }

func (e *coordinationRequestError) Error() string { return e.cause.Error() }
func (e *coordinationRequestError) Unwrap() error { return e.cause }

func (s *Service) reconcileCoordinationWakes(tx *sql.Tx, project string) error {
	if _, err := tx.Exec(`SAVEPOINT coordination_wakes`); err != nil {
		return err
	}
	if err := s.reconcileProjectWakes(tx, project); err != nil {
		if _, rollbackErr := tx.Exec(`ROLLBACK TO coordination_wakes`); rollbackErr != nil {
			return rollbackErr
		}
		log.Printf("coordination wake deferred: %v", err)
	}
	_, err := tx.Exec(`RELEASE coordination_wakes`)
	return err
}

func (s *Service) reconcileCoordinationChild(tx *sql.Tx, j job) error {
	if _, err := tx.Exec(`SAVEPOINT coordination_child_wakes`); err != nil {
		return err
	}
	if err := s.maybeFollowParent(tx, j); err != nil {
		if _, rollbackErr := tx.Exec(`ROLLBACK TO coordination_child_wakes`); rollbackErr != nil {
			return rollbackErr
		}
		log.Printf("coordination child wake deferred: %v", err)
	}
	_, err := tx.Exec(`RELEASE coordination_child_wakes`)
	return err
}

// coordinationValid fences every stage to the original, still-current authority.
func coordinationValid(tx *sql.Tx, source, project, task string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM po_coordination_requests c JOIN projects p ON p.id=c.project_id AND p.po_id=c.po_id AND p.stopped=0 JOIN tasks t ON t.id=c.task_id AND t.project_id=p.id AND t.owner_id=c.po_id AND t.status='assigned' JOIN agents po ON po.id=c.po_id AND po.role='po' AND po.project_id=p.id JOIN agents w ON w.id=c.worker_id AND w.role='worker' AND w.project_id=p.id JOIN project_goals g ON g.project_id=p.id AND g.status='active' JOIN project_goal_revisions rev ON rev.project_id=p.id AND rev.revision=c.goal_revision JOIN task_origins o ON o.task_id=t.id AND o.message_id=c.origin_id JOIN messages orig ON orig.id=o.message_id AND orig.sender='operator' AND orig.recipient='root' AND orig.role='operator' JOIN messages m ON m.id=c.assignment_id AND m.task_id=t.id AND m.project_id=p.id AND m.sender='root' AND m.recipient=c.po_id AND m.role='root' WHERE (c.source_id=? OR c.response_id=?) AND c.project_id=? AND c.task_id=? AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id IN (c.po_id,c.worker_id)) OR (r.kind='job' AND r.id=c.source_job_id)) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending')`, source, source, project, task).Scan(&n)
	if err != nil || n != 1 {
		return false, err
	}
	err = tx.QueryRow(`SELECT count(*) FROM po_coordination_requests c JOIN jobs source ON source.id=c.source_job_id AND source.project_id=c.project_id AND source.task_id=c.task_id AND source.agent_id=c.po_id AND source.kind IN ('assignment','po_continue','po_followup') AND source.status IN ('submitted','running','completed') AND COALESCE(source.diagnostic,'')='' JOIN messages note ON note.id=c.source_id AND note.sender=c.po_id AND note.recipient='root' AND note.role='po' AND note.project_id=c.project_id AND note.task_id=c.task_id JOIN jobs assignment ON assignment.source_id=c.assignment_id AND assignment.task_id=c.task_id AND assignment.project_id=c.project_id AND assignment.agent_id=c.po_id AND assignment.kind='assignment' AND COALESCE(assignment.diagnostic,'')='' AND (assignment.status='completed' OR assignment.id=source.id) WHERE c.source_id=? OR c.response_id=?`, source, source).Scan(&n)
	if err != nil || n != 1 {
		return false, err
	}
	// A private task-scoped instruction arriving after the request cannot be
	// disclosed to Root via a pending coordination turn.
	err = tx.QueryRow(`SELECT count(*) FROM po_coordination_requests c JOIN messages m ON m.project_id=c.project_id AND m.task_id=c.task_id AND m.sender='operator' AND m.recipient=c.po_id AND m.role='operator' WHERE c.source_id=? OR c.response_id=?`, source, source).Scan(&n)
	return n == 0, err
}

func coordinationChildValid(tx *sql.Tx, jobID string, prepared bool) (bool, bool, error) {
	var source, project, parent, path, root string
	var created bool
	err := tx.QueryRow(`SELECT c.response_id,j.project_id,r.task_id,COALESCE(w.path,''),COALESCE(p.path,''),COALESCE(w.created,0) FROM po_coordination_children c JOIN jobs j ON j.id=c.job_id JOIN po_coordination_requests r ON r.response_id=c.response_id LEFT JOIN project_workspace_jobs w ON w.job_id=j.id LEFT JOIN project_workspace_roots p ON p.project_id=j.project_id WHERE c.job_id=? AND r.decision='fresh_allocation'`, jobID).Scan(&source, &project, &parent, &path, &root, &created)
	if err == sql.ErrNoRows {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if root == "" || path != filepath.Join(root, jobID) || (prepared && !created) {
		return true, false, nil
	}
	ok, err := coordinationValid(tx, source, project, parent)
	return true, ok, err
}

func (s *Service) requestRootDecision(tx *sql.Tx, j job, po agent, a runtimeapi.Action) error {
	if !j.Request.POCoordination || j.Request.FastHandoff || j.Request.ReportOnly || j.Request.ParentHoldProgressReview || j.Request.ChildHoldReview || j.Request.ChildReceiptOnly || (j.Kind != "assignment" && j.Kind != "po_continue" && j.Kind != "po_followup") {
		return fmt.Errorf("%w: coordination requires an assigned parent", errWorkflow)
	}
	if a.Project != j.Project || a.Task != "" || a.ReplyTo != "" || len(a.DependsOn) != 0 || a.Model != "" || a.Provider != "" || a.Effort != "" || a.Category != "" || a.ModelReason != "" || strings.TrimSpace(a.Title) == "" || len(a.Title) > 100 || strings.TrimSpace(a.Body) == "" || len(a.Body) > 8192 || a.Recipient == "" {
		return fmt.Errorf("%w: invalid coordination proposal", errWorkflow)
	}
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	var existing int
	if err := tx.QueryRow(`SELECT count(*) FROM po_coordination_requests WHERE source_job_id=?`, j.ID).Scan(&existing); err != nil {
		return err
	}
	if existing != 0 {
		return fmt.Errorf("%w: only one coordination request is allowed per turn", errWorkflow)
	}
	private, err := poHasPrivateOperatorInput(tx, j, po)
	if err != nil {
		return err
	}
	if private {
		return fmt.Errorf("%w: private task cannot be forwarded for coordination", errWorkflow)
	}
	assignment, err := s.poAssignmentSource(tx, j, po.ID)
	if err != nil {
		return err
	}
	var origin, revision string
	var valid int
	err = tx.QueryRow(`SELECT o.message_id,r.revision FROM task_origins o JOIN messages m ON m.id=o.message_id AND m.sender='operator' AND m.recipient='root' AND m.role='operator' JOIN project_goals g ON g.project_id=? AND g.status='active' JOIN project_goal_revisions r ON r.project_id=g.project_id JOIN po_coordination_goal_snapshots snap ON snap.job_id=? AND snap.goal_revision=r.revision WHERE o.task_id=?`, j.Project, j.ID, j.Task).Scan(&origin, &revision)
	if err != nil {
		return fmt.Errorf("%w: coordination authority unavailable", errWorkflow)
	}
	if err = tx.QueryRow(`SELECT count(*) FROM agents w WHERE w.id=? AND w.project_id=? AND w.role='worker' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=w.id)`, a.Recipient, j.Project).Scan(&valid); err != nil {
		return err
	}
	if valid != 1 {
		return fmt.Errorf("%w: coordination worker unavailable", errWorkflow)
	}
	if a.ReuseWorkspaceJob != "" {
		if err = tx.QueryRow(`SELECT count(*) FROM jobs WHERE id=? AND agent_id=? AND project_id=? AND kind='work' AND status='completed'`, a.ReuseWorkspaceJob, a.Recipient, j.Project).Scan(&valid); err != nil {
			return err
		}
		if valid != 1 {
			return fmt.Errorf("%w: prior allocation source unavailable", errWorkflow)
		}
	}
	id := newID()
	if err = addMessage(tx, id, po.ID, root, po.Role, "Request decision on a fresh allocation for the pinned proposal.", j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_coordination_requests(source_id,source_job_id,project_id,task_id,po_id,assignment_id,origin_id,goal_revision,worker_id,title,body,prior_job_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, j.ID, j.Project, j.Task, po.ID, assignment, origin, revision, a.Recipient, a.Title, a.Body, a.ReuseWorkspaceJob); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.enqueue(tx, manager, j.Project, j.Task, id, "root_coordination", "Review only the pinned proposal against the original assignment. Choose fresh_allocation only within that authority; otherwise defer. No worker dispatch or scope expansion.")
}

func coordinationContext(tx *sql.Tx, a agent, project, task, source, kind string) ([]runtimeapi.Message, error) {
	ok, err := coordinationValid(tx, source, project, task)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: coordination authority changed", errWorkflow)
	}
	var po, assignment, origin, worker, title, body, prior, decision string
	err = tx.QueryRow(`SELECT po_id,assignment_id,origin_id,worker_id,title,body,prior_job_id,decision FROM po_coordination_requests WHERE source_id=? OR response_id=?`, source, source).Scan(&po, &assignment, &origin, &worker, &title, &body, &prior, &decision)
	if err != nil {
		return nil, err
	}
	if (kind == "root_coordination" && a.ID != root) || (kind == "po_coordination" && (a.ID != po || (decision != "fresh_allocation" && decision != "defer"))) {
		return nil, fmt.Errorf("%w: coordination recipient changed", errWorkflow)
	}
	var out []runtimeapi.Message
	ids := []string{assignment}
	if kind == "root_coordination" {
		ids = []string{origin, assignment}
	}
	for _, id := range ids {
		var m runtimeapi.Message
		if err = tx.QueryRow(`SELECT id,sender,role,text FROM messages WHERE id=?`, id).Scan(&m.ID, &m.Sender, &m.Role, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	out = append(out, runtimeapi.Message{ID: source, Sender: "service", Role: "system", Text: fmt.Sprintf("Pinned fresh-allocation proposal: worker=%q title=%q prior-source-job=%q. Exact proposed worker brief: %s\nDecision: %s", worker, title, prior, body, decision)})
	if kind == "po_coordination" {
		var m runtimeapi.Message
		if err = tx.QueryRow(`SELECT id,sender,role,text FROM messages WHERE id=? AND sender='root' AND recipient=? AND role='root'`, source, po).Scan(&m.ID, &m.Sender, &m.Role, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Service) answerPODecision(tx *sql.Tx, j job, a agent, result runtimeapi.Result, files []attachmentData) error {
	if a.ID != root || len(result.Actions) != 1 || len(files) != 0 || len(result.Attachments) != 0 || len(result.Text) > 4096 {
		return fmt.Errorf("%w: coordination needs one decision", errWorkflow)
	}
	x := result.Actions[0]
	if x.Type != "answer_po_decision" || x.Project != j.Project || x.Task != j.Task || x.Recipient != "" || x.Title != "" || x.ReplyTo != "" || x.ReuseWorkspaceJob != "" || x.Model != "" || x.Provider != "" || x.Effort != "" || x.Category != "" || x.ModelReason != "" || len(x.DependsOn) != 0 || (x.Body != "fresh_allocation" && x.Body != "defer") {
		return fmt.Errorf("%w: invalid coordination decision", errWorkflow)
	}
	ok, err := coordinationValid(tx, j.Source, j.Project, j.Task)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: coordination authority changed", errWorkflow)
	}
	var po string
	if err = tx.QueryRow(`SELECT po_id FROM po_coordination_requests WHERE source_id=? AND decision=''`, j.Source).Scan(&po); err != nil {
		return fmt.Errorf("%w: coordination already decided", errWorkflow)
	}
	id := newID()
	decisionText := "Coordination decision: " + x.Body
	if reason := strings.TrimSpace(result.Text); reason != "" {
		decisionText += "\n" + reason
	}
	if err = addMessage(tx, id, root, po, "root", decisionText, j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE po_coordination_requests SET response_id=?,decision=? WHERE source_id=? AND decision=''`, id, x.Body, j.Source); err != nil {
		return err
	}
	owner, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	return s.enqueue(tx, owner, j.Project, j.Task, id, "po_coordination", "Either queue the exact pinned proposal with a fresh service-issued allocation, unchanged, or defer. No other effects or scope expansion.")
}

func (s *Service) applyPOCoordination(tx *sql.Tx, j job, a agent, result runtimeapi.Result, files []attachmentData) error {
	if a.Role != "po" || len(result.Actions) > 1 || len(files) != 0 || len(result.Attachments) != 0 {
		return fmt.Errorf("%w: invalid coordination continuation", errWorkflow)
	}
	ok, err := coordinationValid(tx, j.Source, j.Project, j.Task)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: coordination authority changed", errWorkflow)
	}
	if len(result.Actions) == 0 {
		if strings.TrimSpace(result.Text) != "" {
			id, err := outputMessage(tx, a, root, j, result.Text, nil)
			if err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, id)
			return err
		}
		return nil
	}
	var root string
	if err = tx.QueryRow(`SELECT path FROM project_workspace_roots WHERE project_id=?`, j.Project).Scan(&root); err == sql.ErrNoRows {
		return fmt.Errorf("%w: fresh managed workspace unavailable", errWorkflow)
	} else if err != nil {
		return err
	}
	var worker, title, body string
	if err = tx.QueryRow(`SELECT worker_id,title,body FROM po_coordination_requests WHERE response_id=? AND po_id=? AND decision='fresh_allocation'`, j.Source, a.ID).Scan(&worker, &title, &body); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: coordination did not authorize dispatch", errWorkflow)
		}
		return err
	}
	x := result.Actions[0]
	if x.Type != "queue_work_item" || x.Project != j.Project || x.Recipient != worker || x.Title != title || x.Body != body || x.Task != "" || x.ReplyTo != "" || x.ReuseWorkspaceJob != "" || x.Model != "" || x.Provider != "" || x.Effort != "" || x.Category != "" || x.ModelReason != "" || len(x.DependsOn) != 0 {
		return fmt.Errorf("%w: proposal differs from approved coordination", errWorkflow)
	}
	return s.queuePOWorkItem(tx, j, a, x)
}
