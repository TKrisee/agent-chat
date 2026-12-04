package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

type workItemPlanningError struct{ message string }

func (e *workItemPlanningError) Error() string { return e.message }
func (e *workItemPlanningError) Unwrap() error { return errWorkflow }
func workItemPlanning(message string) error    { return &workItemPlanningError{message: message} }

func parentTaskOwned(tx *sql.Tx, j job, po agent) error {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='assigned' AND p.po_id=? AND p.stopped=0 AND NOT EXISTS(SELECT 1 FROM po_work_items WHERE child_task_id=t.id)`, j.Task, j.Project, po.ID, po.ID).Scan(&n)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: parent task unavailable", errWorkflow)
	}
	return nil
}
func (s *Service) createProjectWorker(tx *sql.Tx, j job, po agent, action runtimeapi.Action) error {
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	if err := validateDisplayName(action.Title); err != nil || len(action.Title) > 100 || action.Body != "" || action.Recipient != "" {
		return workItemPlanning("worker requires an exact name only")
	}
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM agents WHERE project_id=? AND name=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=agents.id)`, j.Project, action.Title).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return workItemPlanning("worker name already exists; use the registered roster")
	}
	id := newID()
	providerPort := 0
	if action.Provider != "" {
		if !strings.HasPrefix(action.Provider, "local:") || !clientID.MatchString(strings.TrimPrefix(action.Provider, "local:")) || !validLocalModel(action.Model) {
			return workItemPlanning("requested provider or model is unavailable")
		}
		var enabled bool
		var port int
		e := tx.QueryRow(`SELECT enabled,port FROM local_model_providers WHERE id=?`, action.Provider).Scan(&enabled, &port)
		if errors.Is(e, sql.ErrNoRows) {
			return workItemPlanning("local provider unavailable")
		}
		if e != nil {
			return e
		}
		if !enabled {
			return workItemPlanning("local provider is disabled")
		}
		models, ok := s.cachedModels()
		found := false
		for _, m := range models {
			if m == qualifiedModelID(action.Provider, action.Model) {
				found = true
				break
			}
		}
		if !ok || !found {
			return workItemPlanning("requested provider or model is unavailable")
		}
		providerPort = port
	}
	model, err := s.preferredWorkerModel(tx, action.Model)
	if err != nil {
		return err
	}
	if action.Provider != "" {
		model = action.Model
	}
	effort := s.opts.Effort
	if action.Model != "" || action.Provider != "" {
		effort = ""
	}
	if action.Effort != "" {
		effort = ""
	}
	if action.Effort != "" && (action.Model == "" || model == action.Model) {
		modelID := model
		if action.Provider != "" {
			modelID = qualifiedModelID(action.Provider, model)
		}
		if modelEffortAllowed(s.cachedModelDetails(), modelID, action.Effort) {
			effort = action.Effort
		}
	}
	if _, err := tx.Exec("INSERT INTO agents VALUES(?,?,'worker',?,?,?)", id, action.Title, j.Project, model, effort); err != nil {
		return err
	}
	if action.Effort != "" && effort == "" {
		if _, err := tx.Exec(`INSERT INTO worker_effort_fallbacks(agent_id,requested_effort) VALUES(?,?)`, id, action.Effort); err != nil {
			return err
		}
	}
	if action.Provider != "" {
		if _, err := tx.Exec(`INSERT INTO agent_model_providers(agent_id,provider,port) VALUES(?,?,?)`, id, action.Provider, providerPort); err != nil {
			return err
		}
	}
	if action.Type == "create_one_shot_worker" {
		_, err := tx.Exec("INSERT INTO one_shot_workers(agent_id) VALUES(?)", id)
		return err
	}
	return nil
}

type plannedWorkItem struct {
	independentReport   string
	child               string
	prerequisites       []string
	artifact            string
	preparationSnapshot string
	preparationIssue    string
}

func resolveProjectWorkItemWorker(tx *sql.Tx, project, recipient string) (string, error) {
	rows, err := querySlice(tx, `SELECT id FROM agents WHERE project_id=? AND role='worker' AND (id=? OR name=?)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=agents.id)`,
		func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		}, project, recipient, recipient)
	if err != nil || len(rows) != 1 {
		return "", err
	}
	return rows[0], nil
}

func (s *Service) queuePOWorkItem(tx *sql.Tx, j job, po agent, action runtimeapi.Action, planned ...plannedWorkItem) error {
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	if strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" || action.Recipient == "" {
		return workItemPlanning("work item requires title, instructions, and worker")
	}
	var standingSource standingBacklogSource
	if j.Kind == "po_backlog_plan" {
		var err error
		standingSource, err = standingSourceForNewWork(tx, j.Task, j.Project)
		if err != nil {
			return err
		}
		if standingSource.id != "" {
			action.CleanWorkspace = true
			j.Request.CleanWorkspaceSelection = true
		}
	}
	if action.CleanWorkspace && (!j.Request.CleanWorkspaceSelection || j.Request.FastHandoff || j.Request.ReportOnly || j.Request.ParentHoldProgressReview || j.Request.ChildHoldReview || j.Request.ChildReceiptOnly || action.ReuseWorkspaceJob != "") {
		return workItemPlanning("clean workspace is unavailable or conflicts with workspace reuse")
	}
	if err := guardBacklogFallbackWork(tx, j, action); err != nil {
		return err
	}
	if err := guardSupplementalCandidateReservation(tx, j, action.ExternalIssueID); err != nil {
		return err
	}
	if err := guardStalledBacklogSliceReservation(tx, j.Project, action); err != nil {
		return err
	}

	var prerequisites []string
	var child string
	if len(planned) != 0 {
		child, prerequisites = planned[0].child, planned[0].prerequisites
	} else {
		child = newID()
		var err error
		prerequisites, err = legacyWorkItemDependencies(tx, j.Task, action)
		if err != nil {
			return err
		}
	}
	var independentReport string
	if len(planned) != 0 {
		independentReport = planned[0].independentReport
	}
	if err := guardPendingProductDependency(tx, j.Task, action, prerequisites, independentReport); err != nil {
		return err
	}
	id, err := resolveProjectWorkItemWorker(tx, j.Project, action.Recipient)
	if err != nil {
		return err
	}
	if id == "" {
		return workItemPlanning("worker must identify one same-project worker")
	}
	var dispatch workerDispatchState
	if err := tx.QueryRow(`SELECT `+workerDispatchFences+` FROM agents a WHERE a.id=?`, id).
		Scan(&dispatch.bound, &dispatch.uncertain, &dispatch.reviewPending); err != nil {
		return err
	}
	switch {
	case dispatch.bound:
		return workItemPlanning("one-shot worker already has its work item")
	case dispatch.uncertain:
		return workItemPlanning(fmt.Sprintf("worker %s has an uncertain work outcome; choose another eligible worker for independent work and do not replay or replace the uncertain work", id))
	case dispatch.reviewPending:
		return workItemPlanning("worker has a recovered receipt awaiting PO acceptance")
	}
	worker, err := getAgent(tx, id)
	if err != nil {
		return err
	}
	if standingSource.id != "" && worker.Provider != "" {
		return workItemPlanning("this worker route cannot enforce the standing source sandbox")
	}
	source := newID()
	if _, err = tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,?,?,'queued',?)`, child, j.Project, action.Title, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_work_items(parent_task_id,child_task_id) VALUES(?,?)`, j.Task, child); err != nil {
		return err
	}
	for _, id := range prerequisites {
		if _, err = tx.Exec(`INSERT INTO po_work_dependencies(child_task_id,prerequisite_task_id) VALUES(?,?)`, child, id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`UPDATE one_shot_workers SET child_task_id=? WHERE agent_id=? AND child_task_id IS NULL`, child, id); err != nil {
		return err
	}
	if err = addMessage(tx, source, po.ID, id, "po", action.Body, j.Project, child); err != nil {
		return err
	}
	if len(planned) != 0 && planned[0].artifact != "" {
		bound, err := tx.Exec(`UPDATE po_artifact_requests SET admitted_child_task_id=? WHERE plan_job_id=? AND item_key=? AND replacement_attachment_id=? AND admitted_child_task_id IS NULL`, child, j.ID, action.PlanKey, planned[0].artifact)
		if err != nil {
			return err
		}
		if n, err := bound.RowsAffected(); err != nil || n != 1 {
			return workItemPlanning("replacement no longer belongs to this exact work item")
		}
	}
	if err = s.shareWorkerReferences(tx, j, po, source, action.ReferenceIDs, true); err != nil {
		return err
	}
	if action.ReuseWorkspaceJob != "" {
		if err = s.carryWorkerReferences(tx, j, po, worker.ID, source, action.ReuseWorkspaceJob); err != nil {
			return err
		}
	}
	if err = workflowNotice(tx, j.Project, "work-item:"+child, "The project owner queued a work item for a worker."); err != nil {
		return err
	}
	chosen := worker.Model
	if worker.Provider != "" {
		chosen = qualifiedModelID(worker.Provider, worker.Model)
	}
	var omittedEffort string
	if err = tx.QueryRow(`SELECT COALESCE((SELECT requested_effort FROM worker_effort_fallbacks WHERE agent_id=?),'')`, worker.ID).Scan(&omittedEffort); err != nil {
		return err
	}
	if err = s.notifyModelDeparture(tx, j.Project, child, action.Category, chosen, worker.Effort, omittedEffort, action.ModelReason); err != nil {
		return err
	}
	instructions := action.Body
	if len(planned) != 0 && planned[0].preparationSnapshot != "" {
		evidence, err := bindBacklogPreparationEvidence(tx, planned[0].preparationSnapshot, planned[0].preparationIssue, child, source)
		if err != nil {
			return err
		}
		if evidence.report != "" {
			instructions = evidence.instructions(action.Body)
		}
	}
	if err = s.enqueue(tx, worker, j.Project, child, source, "work", instructions); err != nil {
		return err
	}
	if action.CleanWorkspace {
		if err = s.bindCleanWorkspace(tx, j.Project, worker.ID, source); err != nil {
			return err
		}
	}
	if standingSource.id != "" {
		if err = bindStandingSourceToWork(tx, standingSource, source); err != nil {
			return err
		}
	}
	if j.Kind == "assignment" {
		if _, err = tx.Exec(`INSERT INTO direct_root_children(job_id,child_task_id,parent_task_id) SELECT w.id,?,d.task_id FROM direct_root_assignments d JOIN jobs w ON w.source_id=? AND w.kind='work' AND w.task_id=? WHERE d.task_id=? AND d.assignment_id=?`, child, source, child, j.Task, j.Source); err != nil {
			return err
		}
	} else if len(planned) != 0 && j.Kind != "po_backlog_plan" {
		if _, err = tx.Exec(`INSERT INTO direct_root_children(job_id,child_task_id,parent_task_id) SELECT id,task_id,? FROM jobs WHERE source_id=? AND task_id=? AND kind='work'`, j.Task, source, child); err != nil {
			return err
		}
	}
	if j.Kind == "po_coordination" {
		res, e := tx.Exec(`INSERT INTO po_coordination_children(job_id,response_id) SELECT id,? FROM jobs WHERE agent_id=? AND source_id=? AND kind='work' AND status='pending'`, j.Source, worker.ID, source)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("%w: coordination worker binding unavailable", errWorkflow)
		}
	}
	if j.Request.FastHandoff {
		res, e := tx.Exec(`INSERT INTO root_fast_children(job_id,handoff_source_id) SELECT id,? FROM jobs WHERE agent_id=? AND source_id=? AND kind='work' AND status='pending'`, j.Source, worker.ID, source)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("%w: fast worker binding unavailable", errWorkflow)
		}
	}
	if action.ReuseWorkspaceJob != "" {
		if err = s.reserveWorkspaceReuse(tx, j, po.ID, worker.ID, source, action.ReuseWorkspaceJob); err != nil {
			return err
		}
	}
	if omittedEffort != "" {
		_, err = tx.Exec(`DELETE FROM worker_effort_fallbacks WHERE agent_id=?`, worker.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func legacyWorkItemDependencies(tx *sql.Tx, parent string, action runtimeapi.Action) ([]string, error) {
	var duplicate bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=? AND lower(trim(c.title))=lower(trim(?)))`, parent, action.Title).Scan(&duplicate); err != nil {
		return nil, err
	}
	if duplicate {
		return nil, workItemPlanning("work item title already exists; use the recorded item and do not duplicate work")
	}
	var prerequisites []string
	seen := make(map[string]bool)
	for _, title := range action.DependsOn {
		var id string
		err := tx.QueryRow(`SELECT c.id FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=? AND c.title=?`, parent, title).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) || title == "" {
			return nil, workItemPlanning("dependency must name an existing earlier work item in this parent")
		}
		if err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, workItemPlanning("duplicate work item dependency")
		}
		seen[id] = true
		prerequisites = append(prerequisites, id)
	}
	return prerequisites, nil
}

// c is a review child. Only a terminal batch with the exact persisted fence
// may be ignored; another active task job or a hold still blocks the parent.
const fencedBatchReview = `c.status='review' AND EXISTS(SELECT 1 FROM jobs q JOIN po_review_batch_members b ON b.member_id=q.id JOIN jobs l ON l.id=b.leader_id AND l.kind='po_review_batch' AND l.agent_id=q.agent_id AND l.project_id=q.project_id WHERE q.task_id=c.id AND q.project_id=c.project_id AND q.kind='review' AND q.status='pending' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=c.id) OR (r.kind='job' AND r.id IN (q.id,l.id)) OR (r.kind='agent' AND r.id=q.agent_id)) AND ((l.status='completed' AND q.diagnostic='Batched review needs reconciliation; ask Root before retrying.') OR (l.status='uncertain' AND q.diagnostic='Batched review outcome uncertain; ask Root for reconciliation before retrying.')) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.id NOT IN (q.id,l.id) AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=c.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=c.id AND a.status='pending'))`

const parentOutcomeContextMaxBytes = 64000

func (s *Service) maybeFollowParent(tx *sql.Tx, j job) error {
	var parent string
	err := tx.QueryRow(`SELECT parent_task_id FROM po_work_items WHERE child_task_id=?`, j.Task).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if handled, err := s.finishRetainedCheckoutParent(tx, j, parent); handled || err != nil {
		return err
	}

	// The saved snapshot owns re-planning for its preparation slices.
	// Ordinary parent follow-ups cannot reconstruct their assignment.
	var snapshotSlice bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_rows slice
		JOIN backlog_snapshots saved ON saved.id=slice.snapshot_id AND saved.parent_id=? AND saved.project_id=?
		WHERE slice.child_id=?)`, parent, j.Project, j.Task).Scan(&snapshotSlice); err != nil || snapshotSlice {
		return err
	}

	// A finite supplemental intake publishes each exact review through its own
	// receipt, so an ordinary parent refill would create an extra work turn.
	var supplemental bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_candidate_issue_rows row
	 JOIN local_candidate_intents intent ON intent.origin_id=row.origin_id
	 JOIN jobs assignment ON assignment.id=intent.assignment_job_id AND assignment.task_id=?
	 JOIN jobs work ON work.id=row.worker_job_id AND work.task_id=? AND work.project_id=intent.project_id
	 WHERE intent.project_id=? AND row.disposition IN ('assigned','reviewed'))`, parent, j.Task, j.Project).Scan(&supplemental); err != nil || supplemental {
		return err
	}

	var childStatus string
	if err = tx.QueryRow(`SELECT status FROM tasks WHERE id=? AND project_id=?`, j.Task, j.Project).Scan(&childStatus); err != nil {
		return err
	}
	if childStatus != "completed" && childStatus != "blocked" {
		var fenced bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks c WHERE c.id=? AND c.project_id=? AND `+fencedBatchReview+`)`, j.Task, j.Project).Scan(&fenced); err != nil {
			return err
		}
		if !fenced {
			return nil
		}
	}
	if j.Kind == "review" && j.Status != "completed" {
		if pending, err := localCandidateAcceptedReview(tx, j, false); err != nil || pending {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id) VALUES(?,?,?) ON CONFLICT(job_id) DO NOTHING`, j.ID, parent, j.Task); err != nil {
		return err
	}
	var blockedReviewFence bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM independent_blocked_parent_reviews pin
	 JOIN independent_review_workspaces review ON review.job_id=pin.job_id
	 JOIN jobs old ON old.id=review.uncertain_job_id AND old.task_id=review.parent_task_id AND old.status='uncertain'
	 WHERE review.parent_task_id=? AND review.project_id=?)`, parent, j.Project).Scan(&blockedReviewFence); err != nil || blockedReviewFence {
		return err
	}
	if childStatus == "completed" {
		var finishingPlanReview bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs review WHERE review.id=? AND review.kind IN ('review','po_followup') AND review.status<>'completed'
			AND (EXISTS(SELECT 1 FROM po_assignment_plan_rows r WHERE r.child_task_id=?) OR EXISTS(SELECT 1 FROM po_artifact_requests r WHERE r.sender_child_task_id=?)))`, j.ID, j.Task, j.Task).Scan(&finishingPlanReview); err != nil {
			return err
		}
		if finishingPlanReview {
			// Reconciliation runs after this job is marked completed. Waiting to
			// enqueue pins the accepted receipt and its current reference authority.
			return nil
		}
	}
	var pending int
	if err = tx.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE parent_task_id=? AND delivered_source_id IS NULL`, parent).Scan(&pending); err != nil || pending == 0 {
		return err
	}
	var parentStatus, poID string
	var stopped, open, busy int
	err = tx.QueryRow(`SELECT t.status,t.owner_id,p.stopped,(SELECT count(*) FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id WHERE i.parent_task_id=t.id AND c.status IN ('queued','review','accepted') AND NOT (`+fencedBatchReview+`) AND NOT (c.status='queued' AND (EXISTS(SELECT 1 FROM po_work_dependencies d JOIN tasks prerequisite ON prerequisite.id=d.prerequisite_task_id WHERE d.child_task_id=c.id AND prerequisite.status!='completed') OR (EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=c.id AND q.kind='work' AND q.status='pending' AND EXISTS(SELECT 1 FROM jobs u WHERE u.agent_id=q.agent_id AND u.kind='work' AND u.status='uncertain' AND u.id<>q.id)) AND NOT EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=c.id AND q.kind='work' AND q.status IN ('submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=c.id AND q.kind='work' AND q.status='pending' AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.agent_id=q.agent_id AND u.kind='work' AND u.status='uncertain' AND u.id<>q.id)))))),(SELECT count(*) FROM jobs q WHERE q.task_id=t.id AND q.status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending')+(SELECT count(*) FROM task_holds h WHERE h.task_id=t.id AND h.status='active') FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id WHERE t.id=? AND t.project_id=?`, parent, j.Project).Scan(&parentStatus, &poID, &stopped, &open, &busy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var blockedPending bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_parent_outcome_events e JOIN tasks c ON c.id=e.child_task_id JOIN jobs outcome ON outcome.id=e.job_id WHERE e.parent_task_id=? AND e.delivered_source_id IS NULL AND (c.status='blocked' OR outcome.status='uncertain'))`, parent).Scan(&blockedPending); err != nil {
		return err
	}
	if parentStatus != "assigned" || stopped != 0 {
		return nil
	}
	if busy != 0 {
		return s.enqueueIndependentParentOutcome(tx, j.Project, parent, poID)
	}
	if open != 0 && !blockedPending {
		refill, err := s.refillFreedLane(tx, parent, j.Project, poID)
		if err != nil || !refill {
			return err
		}
	}
	return s.enqueueParentOutcomeFollowup(tx, j, parent, poID, false)
}

func (s *Service) enqueueParentOutcomeFollowup(tx *sql.Tx, j job, parent, poID string, reconsidered bool) error {
	var trigger string
	assignment, err := s.poAssignmentSource(tx, job{Task: parent, Project: j.Project}, poID)
	if err != nil {
		return err
	}
	// Each completed parent turn starts a distinct child-work round.
	if err = tx.QueryRow(`SELECT id FROM jobs WHERE agent_id=? AND status='completed' AND (task_id=? AND kind IN ('assignment','po_continue','po_followup') OR kind='po_backlog_plan' AND source_id IN (SELECT turn.source_id FROM backlog_plan_turns turn JOIN backlog_snapshots b ON b.id=turn.snapshot_id WHERE b.parent_id=?)) ORDER BY rowid DESC LIMIT 1`, poID, parent, parent).Scan(&trigger); err != nil {
		return err
	}
	// A rejected or ended saved-backlog follow-up cannot authenticate the next
	// round; the PO's review of the child outcome becomes its causal trigger.
	var ended bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs t JOIN backlog_snapshots b ON b.parent_id=t.task_id
		JOIN jobs r ON r.id=? AND r.kind='review' AND r.agent_id=t.agent_id AND COALESCE(r.diagnostic,'')=''
		WHERE t.id=? AND t.kind='po_followup' AND (COALESCE(t.diagnostic,'')<>''
			OR EXISTS(SELECT 1 FROM workflow_notices n WHERE n.event_key IN ('backlog-followup-ended:'||t.id,'backlog-transfer-assessment-ended:'||t.id))))`,
		j.ID, trigger).Scan(&ended); err != nil {
		return err
	}
	if ended {
		trigger = j.ID
	}
	type outcome struct{ id, line string }
	rows, err := querySlice(tx, `SELECT c.id,c.title,c.status,COALESCE((SELECT m.text FROM messages m WHERE m.task_id=c.id AND m.sender=? AND m.recipient=? ORDER BY m.seq DESC LIMIT 1),''),COALESCE((SELECT q.diagnostic FROM jobs q JOIN po_review_batch_members b ON b.member_id=q.id JOIN jobs l ON l.id=b.leader_id WHERE q.task_id=c.id AND q.status='pending' AND l.status IN ('completed','uncertain') AND q.diagnostic IN ('Batched review needs reconciliation; ask Root before retrying.','Batched review outcome uncertain; ask Root for reconciliation before retrying.') LIMIT 1),'')
		FROM tasks c WHERE c.id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=? UNION
		SELECT child_task_id FROM (`+acceptedPlanSupersessions+`) WHERE prior_parent_id=?) ORDER BY c.rowid`, func(rows *sql.Rows) (outcome, error) {
		var id, title, status, text, diagnostic string
		e := rows.Scan(&id, &title, &status, &text, &diagnostic)
		if diagnostic != "" {
			text = diagnostic + " " + text
		}
		text = strings.ToValidUTF8(text, "�")
		if len(text) > 2000 {
			end := 1997
			for end > 0 && !utf8.RuneStart(text[end]) {
				end--
			}
			text = text[:end] + "…"
		}
		return outcome{id, strings.ToValidUTF8(title, "�") + " [" + status + "]: " + text}, e
	}, poID, poID, parent, parent)
	if err != nil {
		return err
	}
	// Include the triggering child, then the newest other outcomes; retain their
	// original order and leave room for an explicit omission notice.
	selected := make([]bool, len(rows))
	used := 0
	for i, row := range rows {
		if row.id == j.Task && len(row.line)+1 <= parentOutcomeContextMaxBytes-256 {
			selected[i] = true
			used += len(row.line) + 1
			break
		}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if !selected[i] && used+len(rows[i].line)+1 <= parentOutcomeContextMaxBytes-256 {
			selected[i] = true
			used += len(rows[i].line) + 1
		}
	}
	lines := make([]string, 0, len(rows))
	for i, row := range rows {
		if selected[i] {
			lines = append(lines, row.line)
		}
	}
	summary := "Work item outcomes:\n"
	if omitted := len(rows) - len(lines); omitted > 0 {
		summary += fmt.Sprintf("%d other outcomes omitted from this summary; records remain available.\n", omitted)
	}
	summary += strings.Join(lines, "\n")
	source := newID()
	if err = addMessage(tx, source, "service", poID, "system", summary, j.Project, parent); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, trigger, assignment); err != nil {
		return err
	}
	po, err := getAgent(tx, poID)
	if err != nil {
		return err
	}
	instructions := "Review the recorded child work item outcomes. Continue independent authorized work via new work items, or report the completed full scope only after all required child work is complete. Preserve stops and uncertain effects; do not repeat prior work."
	if reconsidered {
		instructions = "The reconsidered work for this assignment has been accepted. Report the verified outcomes for this original scope to Root. Preserve stops and uncertain effects and do not repeat the successor work."
	}
	if reconsidered {
		if _, err = tx.Exec(`INSERT INTO po_replan_parent_wakes(prior_task_id,source_id) VALUES(?,?)`, parent, source); err != nil {
			return err
		}
	}
	if !reconsidered {
		instructions, err = bindDenialFollowThrough(tx, j.Project, parent, poID, source, instructions)
		if err != nil {
			return err
		}
	}
	if err := s.enqueue(tx, po, j.Project, parent, source, "po_followup", instructions, j.ID); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=? WHERE parent_task_id=? AND delivered_source_id IS NULL`, source, parent)
	return err
}

// A successful dispatch is progress and warrants one coalesced planning turn.
// If the PO has nothing else to dispatch while children run, it may wait.
func (s *Service) followWorkPlanning(tx *sql.Tx, j job, po agent) error {
	if err := parentTaskOwned(tx, j, po); err != nil {
		return err
	}
	var busy int
	if err := tx.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND id<>? AND kind='po_followup' AND status IN ('pending','submitted','running')`, j.Task, j.ID).Scan(&busy); err != nil {
		return err
	}
	if busy != 0 {
		return nil
	}
	assignment, err := s.poAssignmentSource(tx, j, po.ID)
	if err != nil {
		return err
	}
	source := newID()
	if err = addMessage(tx, source, "service", po.ID, "system", "A work item was queued. Plan other independent authorized work now, or wait for current outcomes.", j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, j.ID, assignment); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_planning_wakes(source_id) VALUES(?)`, source); err != nil {
		return err
	}
	instructions, err := bindDenialFollowThrough(tx, j.Project, j.Task, po.ID, source, "Continue planning the original parent assignment. Queue other independent work items if ready; otherwise wait for current child outcomes. Never repeat uncertain effects or bypass stops.")
	if err != nil {
		return err
	}
	return s.enqueue(tx, po, j.Project, j.Task, source, "po_followup", instructions, j.ID)
}
