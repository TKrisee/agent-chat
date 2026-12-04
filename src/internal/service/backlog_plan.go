package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

var backlogIssueID = regexp.MustCompile(`^[A-Z][A-Z0-9]{0,15}-[1-9][0-9]{0,9}$`)

// createBacklogSnapshot records the authenticated operator's explicit snapshot;
// pagination completeness is an operator attestation, not a live Linear claim.
func (s *Service) createBacklogSnapshot(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid snapshot", 400)
		return
	}
	id, project, source := r.PostForm.Get("id"), r.PathValue("id"), strings.TrimSpace(r.PostForm.Get("source_project"))
	ids, revs, titles, statuses, states, descriptions := r.PostForm["issue_id"], r.PostForm["revision"], r.PostForm["title"], r.PostForm["status"], r.PostForm["state_type"], r.PostForm["description"]
	if len(r.PostForm) != 9 || len(r.PostForm["id"]) != 1 || len(r.PostForm["source_project"]) != 1 || len(r.PostForm["pagination_complete"]) != 1 || r.PostForm.Get("pagination_complete") != "true" || !continuationID.MatchString(id) || source == "" || len(source) > 256 || len(ids) == 0 || len(ids) > 512 || len(revs) != len(ids) || len(titles) != len(ids) || len(statuses) != len(ids) || len(states) != len(ids) || len(descriptions) != len(ids) {
		http.Error(w, "Invalid snapshot", 400)
		return
	}
	seen := map[string]bool{}
	for i, v := range ids {
		if !backlogIssueID.MatchString(v) || seen[v] || strings.TrimSpace(revs[i]) == "" || len(revs[i]) > 128 || strings.TrimSpace(titles[i]) == "" || len(titles[i]) > 300 || len(statuses[i]) > 128 || (states[i] != "backlog" && states[i] != "unstarted" && states[i] != "started" && states[i] != "completed" && states[i] != "canceled") || len(descriptions[i]) > 8192 {
			http.Error(w, "Invalid snapshot issue", 400)
			return
		}
		seen[v] = true
	}
	err := s.write(func(tx *sql.Tx) error {
		var oldProject, oldParent, oldSource string
		e := tx.QueryRow(`SELECT project_id,parent_id,source_project FROM backlog_snapshots WHERE id=?`, id).Scan(&oldProject, &oldParent, &oldSource)
		if e == nil {
			if oldProject != project || oldSource != source {
				return errConflict
			}
			var n int
			if e = tx.QueryRow(`SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=?`, id).Scan(&n); e != nil {
				return e
			}
			if n != len(ids) {
				return errConflict
			}
			for i, v := range ids {
				var issue, rev, title, status, state, description string
				if e = tx.QueryRow(`SELECT issue_id,revision,title,source_status,state_type,description FROM backlog_snapshot_issues WHERE snapshot_id=? AND ordinal=?`, id, i).Scan(&issue, &rev, &title, &status, &state, &description); e != nil {
					return e
				}
				if issue != v || rev != revs[i] || title != titles[i] || status != statuses[i] || state != states[i] || description != descriptions[i] {
					return errConflict
				}
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var po, grant, revision string
		e = tx.QueryRow(`SELECT p.po_id,a.origin_id,g.goal_revision FROM projects p JOIN authorized_root_backlog_intakes a ON a.project_id=p.id AND a.po_id=p.po_id JOIN root_backlog_grants g ON g.origin_id=a.origin_id WHERE p.id=? AND p.stopped=0`, project).Scan(&po, &grant, &revision)
		if errors.Is(e, sql.ErrNoRows) {
			return errConflict
		}
		if e != nil {
			return e
		}
		parent, assignment := newID(), newID()
		var n int
		if e = tx.QueryRow(`SELECT count(*) FROM backlog_snapshots WHERE project_id=? AND status='planning'`, project).Scan(&n); e != nil {
			return e
		}
		if n != 0 {
			return errConflict
		}
		if e = addMessage(tx, id, operator, po, "operator", "Plan the authenticated complete paginated issue snapshot under the current authorized backlog grant; coverage refers only to this pinned snapshot.", project, ""); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,?,?,'assigned',?)`, parent, project, "Plan pinned backlog snapshot "+id, po); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, parent, id); e != nil {
			return e
		}
		if e = addMessage(tx, assignment, "service", po, "system", "Plan the pinned snapshot only within the authenticated current backlog scope.", project, parent); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO backlog_snapshots(id,project_id,parent_id,po_id,grant_origin,goal_revision,assignment_id,source_project) VALUES(?,?,?,?,?,?,?,?)`, id, project, parent, po, grant, revision, assignment, source); e != nil {
			return e
		}
		for i, v := range ids {
			if _, e = tx.Exec(`INSERT INTO backlog_snapshot_issues(snapshot_id,issue_id,revision,title,source_status,state_type,description,ordinal) VALUES(?,?,?,?,?,?,?,?)`, id, v, revs[i], titles[i], statuses[i], states[i], descriptions[i], i); e != nil {
				return e
			}
		}
		return s.scheduleBacklogPlan(tx, id)
	})
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errAbsent) || errors.Is(err, errWorkflow) {
			http.Error(w, "Snapshot unavailable", 409)
		} else {
			http.Error(w, "Snapshot failed", 500)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
	s.signal()
}

func backlogSnapshotCurrent(tx *sql.Tx, id string) (bool, error) {
	return backlogSnapshotCurrentAtParentStatus(tx, id, "assigned")
}

func backlogSnapshotCurrentAtParentStatus(tx *sql.Tx, id, parentStatus string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM backlog_snapshots b JOIN authorized_root_backlog_intakes a ON a.origin_id=b.grant_origin AND a.project_id=b.project_id AND a.po_id=b.po_id JOIN root_backlog_grants g ON g.origin_id=a.origin_id AND g.goal_revision=b.goal_revision JOIN projects p ON p.id=b.project_id AND p.po_id=b.po_id AND p.stopped=0 JOIN tasks t ON t.id=b.parent_id AND t.project_id=p.id AND t.owner_id=p.po_id AND t.status=? WHERE b.id=? AND b.status='planning' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=t.id) OR (x.kind='agent' AND x.id=b.po_id)) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM project_goals goal WHERE goal.project_id=p.id AND goal.status<>'active') AND NOT EXISTS(SELECT 1 FROM project_goal_revisions revision WHERE revision.project_id=p.id AND revision.revision<>b.goal_revision)`, parentStatus, id).Scan(&n)
	return n == 1, err
}

// Accepted saved rows can keep flowing when optional PO planning ends without
// a valid action. Initial or partial snapshots still need planning authority.
func acceptedBacklogFollowupCurrent(tx *sql.Tx, j job, po agent) (bool, error) {
	if j.Kind != "po_followup" || j.Task == "" {
		return false, nil
	}
	var saved bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=?
		AND b.project_id=? AND b.po_id=? AND b.status='planning'
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition=''))`,
		j.Task, j.Project, po.ID).Scan(&saved); err != nil || !saved {
		return false, err
	}
	f, err := readPOFollowup(tx, j.Source)
	if err != nil {
		return false, err
	}
	return backlogFollowupAssignmentCurrent(tx, po, j.Project, j.Task, j.Source, "", f)
}

// A rejected decision must not stall accepted saved rows that still need work.
// An exhausted plan keeps the ordinary Root follow-up. Neither case replays the rejected result.
func savedBacklogSurvivesRejectedApproval(tx *sql.Tx, j job) (bool, error) {
	var snapshot string
	err := tx.QueryRow(`SELECT b.id FROM backlog_snapshots b
		WHERE b.parent_id=? AND b.project_id=? AND b.po_id=? AND b.status='planning'
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND EXISTS(SELECT 1 FROM backlog_snapshot_issues ready LEFT JOIN tasks child ON child.id=ready.child_id
			WHERE ready.snapshot_id=b.id AND ready.disposition='ready'
			AND (ready.child_id IS NULL OR child.status IN ('assigned','queued','review','accepted'))
			AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=child.id))`,
		j.Task, j.Project, j.Agent).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return backlogSnapshotCurrent(tx, snapshot)
}

func (s *Service) scheduleBacklogPlan(tx *sql.Tx, snapshot string) error {
	if err := s.recoverBacklogFollowup(tx, snapshot); err != nil {
		return err
	}
	if err := s.scheduleBacklogPlanTurn(tx, snapshot, ""); err != nil {
		return err
	}
	if err := s.scheduleBacklogTransferAssessment(tx, snapshot); err != nil {
		return err
	}
	_, err := s.scheduleStalledBacklogPreparation(tx, snapshot, "", "")
	return err
}

// Only the operator reconciliation transaction supplies a replaced source.
func (s *Service) scheduleBacklogPlanTurn(tx *sql.Tx, snapshot, replacedSource string) error {
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	var project, parent, po, assignment, scope string
	if err = tx.QueryRow(`SELECT b.project_id,b.parent_id,b.po_id,b.assignment_id,g.scope FROM backlog_snapshots b JOIN root_backlog_grants g ON g.origin_id=b.grant_origin WHERE b.id=?`, snapshot).Scan(&project, &parent, &po, &assignment, &scope); err != nil {
		return err
	}
	var busy int
	if err = tx.QueryRow(`SELECT count(*) FROM backlog_plan_turns t JOIN jobs j ON j.source_id=t.source_id WHERE t.snapshot_id=? AND t.source_id<>? AND j.status IN ('pending','submitted','running','uncertain')`, snapshot, replacedSource).Scan(&busy); err != nil {
		return err
	}
	if busy != 0 {
		return nil
	}
	issues, err := querySlice(tx, `SELECT issue_id,revision,title,source_status,state_type,description FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition='' ORDER BY ordinal LIMIT 24`, func(r *sql.Rows) (runtimeapi.BacklogIssue, error) {
		var i runtimeapi.BacklogIssue
		e := r.Scan(&i.ID, &i.Revision, &i.Title, &i.Status, &i.StateType, &i.Description)
		return i, e
	}, snapshot)
	if err != nil {
		return err
	}
	if len(issues) == 0 {
		return s.admitBacklogReady(tx, snapshot)
	}
	var cursor int
	if err = tx.QueryRow(`SELECT min(ordinal) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition=''`, snapshot).Scan(&cursor); err != nil {
		return err
	}
	var exists int
	if err = tx.QueryRow(`SELECT count(*) FROM backlog_plan_turns WHERE snapshot_id=? AND first_ordinal=?`, snapshot, cursor).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 && replacedSource == "" {
		return nil
	} // failed or uncertain turns require explicit reconciliation
	workers, err := querySlice(tx, `SELECT id,name FROM agents a WHERE project_id=? AND role='worker' AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id) ORDER BY id LIMIT 65`, func(r *sql.Rows) (runtimeapi.BacklogWorker, error) {
		var v runtimeapi.BacklogWorker
		e := r.Scan(&v.ID, &v.Name)
		return v, e
	}, project)
	if err != nil {
		return err
	}
	if len(workers) > 64 {
		return fmt.Errorf("%w: worker inventory exceeds planning limit", errWorkflow)
	}
	existing, err := querySlice(tx, `SELECT t.id,t.title,t.status,EXISTS(SELECT 1 FROM jobs j WHERE j.task_id=t.id AND j.status='uncertain'),EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active'),EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending') FROM tasks t WHERE t.project_id=? AND t.id<>? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) ORDER BY t.rowid LIMIT 2049`, func(r *sql.Rows) (runtimeapi.BacklogExistingTask, error) {
		var v runtimeapi.BacklogExistingTask
		e := r.Scan(&v.ID, &v.Title, &v.Status, &v.Uncertain, &v.Held, &v.ApprovalPending)
		return v, e
	}, project, parent)
	if err != nil {
		return err
	}
	if len(existing) > 2048 {
		return fmt.Errorf("%w: task inventory exceeds planning limit", errWorkflow)
	}
	ids, err := querySlice(tx, `SELECT issue_id FROM backlog_snapshot_issues WHERE snapshot_id=? ORDER BY ordinal`, func(r *sql.Rows) (string, error) { var v string; e := r.Scan(&v); return v, e }, snapshot)
	if err != nil {
		return err
	}
	actor, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	if actor.Provider != "" {
		return fmt.Errorf("%w: planning provider unavailable", errWorkflow)
	}
	source, jobID := newID(), newID()
	if err = addMessage(tx, source, "service", po, "system", "Plan this pinned issue chunk within the existing authorized scope.", project, ""); err != nil {
		return err
	}
	if replacedSource == "" {
		if _, err = tx.Exec(`INSERT INTO backlog_plan_turns(source_id,snapshot_id,first_ordinal) VALUES(?,?,?)`, source, snapshot, cursor); err != nil {
			return err
		}
	} else {
		change, err := tx.Exec(`UPDATE backlog_plan_turns SET source_id=? WHERE source_id=? AND snapshot_id=? AND first_ordinal=?`, source, replacedSource, snapshot, cursor)
		if err != nil {
			return err
		}
		n, err := change.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errConflict
		}
	}
	standingSource, err := currentStandingSource(tx, snapshot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	direction, err := standingBacklogDirectionContext(tx, snapshot)
	if err != nil {
		return err
	}
	req := runtimeapi.Request{ID: jobID, AgentID: po, Role: "po", ProjectID: project, Kind: "po_backlog_plan", Workspace: s.workspace(project), Model: actor.Model, Effort: actor.Effort, Instructions: "Plan only the pinned issue snapshot within this existing operator grant: " + scope + standingSourcePlanningText(standingSource), BacklogPlan: &runtimeapi.BacklogPlanInput{SnapshotID: snapshot, ParentTaskID: parent, Cursor: cursor, Issues: issues, Workers: workers, ExistingTasks: existing, DependencyIssueIDs: ids}}
	req.BacklogPlan.StandingGuidance = direction
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'pending',?,?)`, jobID, po, project, source, "po_backlog_plan", body, now())
	return err
}

func (s *Service) applyBacklogPlan(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	p := j.Request.BacklogPlan
	if j.Kind != "po_backlog_plan" || j.Request.Role != "po" || p == nil || len(result.Attachments) != 0 || len(files) != 0 || (len(result.Actions) < len(p.Issues) || len(result.Actions) > 2*len(p.Issues)) || len(p.Issues) == 0 || len(p.Issues) > 24 {
		return fmt.Errorf("%w: invalid backlog plan chunk", errWorkflow)
	}
	var snapshot, parent, project, po string
	var cursor int
	if err := tx.QueryRow(`SELECT b.id,t.first_ordinal,b.parent_id,b.project_id,b.po_id FROM backlog_plan_turns t JOIN backlog_snapshots b ON b.id=t.snapshot_id WHERE t.source_id=?`, j.Source).Scan(&snapshot, &cursor, &parent, &project, &po); err != nil || snapshot != p.SnapshotID || cursor != p.Cursor || parent != p.ParentTaskID || project != j.Project || po != j.Agent || j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project || j.Request.TaskID != "" {
		return fmt.Errorf("%w: plan binding changed", errWorkflow)
	}
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: plan authority changed", errWorkflow)
	}
	allowed := map[string]string{}
	for i, issue := range p.Issues {
		var id, rev string
		if err = tx.QueryRow(`SELECT issue_id,revision FROM backlog_snapshot_issues WHERE snapshot_id=? AND ordinal=?`, snapshot, cursor+i).Scan(&id, &rev); err != nil || id != issue.ID || rev != issue.Revision {
			return fmt.Errorf("%w: pinned issue chunk changed", errWorkflow)
		}
		allowed[issue.ID] = issue.Revision
	}
	if len(allowed) != len(p.Issues) {
		return fmt.Errorf("%w: duplicate plan input", errWorkflow)
	}
	delivery, preparations, prepRequired, err := splitSnapshotPreparation(p, result.Actions)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, a := range delivery {
		if a.Type != "plan_backlog_issue" || seen[a.BacklogIssueID] || allowed[a.BacklogIssueID] == "" || allowed[a.BacklogIssueID] != a.BacklogIssueRevision || (a.BacklogDisposition != "ready" && a.BacklogDisposition != "blocked" && a.BacklogDisposition != "no_action") || strings.TrimSpace(a.Body) == "" || len(a.Body) > 8192 || a.Project != "" && a.Project != j.Project || a.Task != "" || a.ReplyTo != "" || a.ReuseWorkspaceJob != "" || a.Model != "" || a.Provider != "" || a.Effort != "" || a.Category != "" || a.ModelReason != "" || len(a.ReferenceIDs) != 0 || len(a.DependsOn) > 512 {
			return fmt.Errorf("%w: invalid plan row", errWorkflow)
		}
		if a.BacklogDisposition == "ready" && (a.Recipient == "" || strings.TrimSpace(a.Title) == "" || len(a.Title) > 200) {
			return fmt.Errorf("%w: ready issue needs worker and work title", errWorkflow)
		}
		var state string
		if err = tx.QueryRow(`SELECT state_type FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id=?`, snapshot, a.BacklogIssueID).Scan(&state); err != nil {
			return err
		}
		if a.BacklogDisposition == "ready" && (state == "completed" || state == "canceled") {
			return fmt.Errorf("%w: terminal issue cannot be queued", errWorkflow)
		}
		if a.BacklogDisposition == "no_action" && (a.Recipient != "" || len(a.DependsOn) != 0) {
			return fmt.Errorf("%w: invalid no-action issue", errWorkflow)
		}
		seen[a.BacklogIssueID] = true
		var worker string
		if a.Recipient != "" {
			var n int
			if err = tx.QueryRow(`SELECT count(*),COALESCE(min(id),'') FROM agents WHERE id=? AND project_id=? AND role='worker' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=agents.id)`, a.Recipient, j.Project).Scan(&n, &worker); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("%w: worker unavailable", errWorkflow)
			}
		}
		title, brief, reason := "", "", a.Body
		if a.BacklogDisposition == "ready" {
			title = a.BacklogIssueID + " " + a.Title
			brief = a.Body
			reason = ""
		}
		res, e := tx.Exec(`UPDATE backlog_snapshot_issues SET disposition=?,worker_id=?,work_title=?,brief=?,reason=? WHERE snapshot_id=? AND issue_id=? AND revision=? AND disposition=''`, a.BacklogDisposition, worker, title, brief, reason, snapshot, a.BacklogIssueID, a.BacklogIssueRevision)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("%w: plan row changed", errWorkflow)
		}
		deps := map[string]bool{}
		for _, dep := range a.DependsOn {
			if dep == runtimeapi.BacklogPreparationDependencyPrefix+a.BacklogIssueID {
				continue
			}
			if dep == a.BacklogIssueID || deps[dep] {
				return fmt.Errorf("%w: invalid dependency", errWorkflow)
			}
			deps[dep] = true
			if _, e = tx.Exec(`INSERT INTO backlog_issue_dependencies(snapshot_id,issue_id,prerequisite_id) VALUES(?,?,?)`, snapshot, a.BacklogIssueID, dep); e != nil {
				return fmt.Errorf("%w: unknown dependency", errWorkflow)
			}
		}
	}
	if err = saveSnapshotPreparations(tx, snapshot, project, preparations, prepRequired); err != nil {
		return err
	}
	var cycles int
	if err = tx.QueryRow(`WITH RECURSIVE edges(issue_id,prerequisite_id) AS (
		SELECT issue_id,prerequisite_id FROM backlog_issue_dependencies WHERE snapshot_id=?
		UNION SELECT p.issue_id,d.prerequisite_id FROM backlog_preparation_dependencies d
		JOIN backlog_issue_preparations p ON p.snapshot_id=d.snapshot_id AND p.issue_id=d.issue_id
		WHERE d.snapshot_id=? AND p.required_for_delivery=1
	), paths(start,node) AS (
		SELECT issue_id,prerequisite_id FROM edges
		UNION SELECT p.start,e.prerequisite_id FROM paths p JOIN edges e ON e.issue_id=p.node
	) SELECT count(*) FROM paths WHERE start=node`, snapshot, snapshot).Scan(&cycles); err != nil {
		return err
	}
	if cycles != 0 {
		return fmt.Errorf("%w: cyclic backlog dependencies", errWorkflow)
	}
	return nil
}

func (s *Service) admitBacklogReady(tx *sql.Tx, snapshot string) error {
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !ok {
		return err
	}
	var remaining int
	if err = tx.QueryRow(`SELECT count(*) FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition=''`, snapshot).Scan(&remaining); err != nil || remaining != 0 {
		return err
	}
	var project, parent, po string
	if err = tx.QueryRow(`SELECT project_id,parent_id,po_id FROM backlog_snapshots WHERE id=?`, snapshot).Scan(&project, &parent, &po); err != nil {
		return err
	}
	actor, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	if err = s.admitSnapshotPreparations(tx, snapshot, project, parent, actor); err != nil {
		return err
	}

	type item struct {
		id, worker, title, brief string
		changedWorkerBound       bool
	}
	items, err := querySlice(tx, `SELECT i.issue_id,COALESCE(staff.new_worker_id,i.worker_id),i.work_title,i.brief,EXISTS(SELECT 1 FROM backlog_distinct_scopes d WHERE d.snapshot_id=i.snapshot_id AND d.issue_id=i.issue_id AND d.worker_id<>COALESCE(staff.new_worker_id,i.worker_id)) FROM backlog_snapshot_issues i LEFT JOIN snapshot_staffing_current staff ON staff.snapshot_id=i.snapshot_id AND staff.issue_id=i.issue_id WHERE i.snapshot_id=? AND i.disposition='ready' AND i.child_id IS NULL
		AND NOT EXISTS(SELECT 1 FROM backlog_issue_preparations prep
			LEFT JOIN tasks prepared ON prepared.id=prep.child_id
			LEFT JOIN accepted_task_reports receipt ON receipt.task_id=prepared.id
			WHERE prep.snapshot_id=i.snapshot_id AND prep.issue_id=i.issue_id AND prep.required_for_delivery=1
			AND (prepared.id IS NULL OR prepared.status<>'completed' OR receipt.task_id IS NULL))
		AND NOT EXISTS(SELECT 1 FROM backlog_issue_dependencies d JOIN backlog_snapshot_issues p ON p.snapshot_id=d.snapshot_id AND p.issue_id=d.prerequisite_id LEFT JOIN tasks t ON t.id=p.child_id WHERE d.snapshot_id=i.snapshot_id AND d.issue_id=i.issue_id AND (NOT (p.disposition='no_action' AND p.state_type='completed') AND (p.disposition!='ready' OR t.status IS NULL OR t.status!='completed'))) ORDER BY i.ordinal LIMIT 512`, func(r *sql.Rows) (item, error) {
		var v item
		e := r.Scan(&v.id, &v.worker, &v.title, &v.brief, &v.changedWorkerBound)
		return v, e
	}, snapshot)
	if err != nil {
		return err
	}
	for _, v := range items {
		if v.changedWorkerBound {
			if _, err = tx.Exec(`UPDATE backlog_snapshot_issues SET reason=? WHERE snapshot_id=? AND issue_id=?`, "The current worker differs from the worker reserved by a scope grant.", snapshot, v.id); err != nil {
				return err
			}
			continue
		}
		overlaps, err := backlogIssueOverlaps(tx, snapshot, project, parent, v.id, "")
		if err != nil {
			return err
		}
		valid := false
		if len(overlaps) > 0 {
			valid, err = backlogDistinctValid(tx, snapshot, v.id)
			if err != nil {
				return err
			}
		}
		if len(overlaps) > 0 && !valid {
			if _, err = tx.Exec(`UPDATE backlog_snapshot_issues SET reason='Existing task references this issue; reconcile it before admission.' WHERE snapshot_id=? AND issue_id=?`, snapshot, v.id); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.Exec(`SAVEPOINT backlog_admit`); err != nil {
			return err
		}
		child := newID()
		e := s.queuePOWorkItem(tx, job{Project: project, Task: parent, Agent: po, Kind: "po_backlog_plan"}, actor, runtimeapi.Action{Type: "queue_work_item", Project: project, Recipient: v.worker, Title: v.title, Body: v.brief}, plannedWorkItem{child: child, preparationSnapshot: snapshot, preparationIssue: v.id})
		if e != nil {
			if _, err = tx.Exec(`ROLLBACK TO backlog_admit`); err != nil {
				return err
			}
			if _, err = tx.Exec(`RELEASE backlog_admit`); err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE backlog_snapshot_issues SET reason=? WHERE snapshot_id=? AND issue_id=?`, "Admission awaits current worker, workspace, or authorization checks.", snapshot, v.id); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.Exec(`UPDATE backlog_snapshot_issues SET child_id=?,reason='' WHERE snapshot_id=? AND issue_id=?`, child, snapshot, v.id); err != nil {
			return err
		}
		if _, err = tx.Exec(`RELEASE backlog_admit`); err != nil {
			return err
		}
	}
	return nil
}

// A clean blocked parent cannot admit its saved rows. Keep other snapshots'
// ownership intact, including partial plans and any protected or uncertain parent.
const owningBacklogPlan = ` FROM backlog_snapshots b
 JOIN authorized_root_backlog_intakes a ON a.origin_id=b.grant_origin AND a.project_id=b.project_id AND a.po_id=b.po_id
 JOIN root_backlog_grants g ON g.origin_id=a.origin_id AND g.goal_revision=b.goal_revision
 JOIN projects project ON project.id=b.project_id AND project.po_id=b.po_id AND project.stopped=0
 JOIN tasks parent ON parent.id=b.parent_id AND parent.project_id=b.project_id AND parent.owner_id=b.po_id
 WHERE b.status='planning'
 AND NOT EXISTS(SELECT 1 FROM project_goals goal WHERE goal.project_id=project.id AND goal.status<>'active')
 AND NOT EXISTS(SELECT 1 FROM project_goal_revisions rev WHERE rev.project_id=project.id AND rev.revision<>b.goal_revision)
 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=b.parent_id) OR (x.kind='agent' AND x.id=b.po_id))
 AND NOT (
  parent.status='blocked'
  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=parent.id AND h.status='active')
  AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=parent.id AND ap.status='pending')
  AND NOT EXISTS(SELECT 1 FROM jobs active WHERE active.task_id=parent.id AND active.status IN ('pending','submitted','running','uncertain'))
  AND EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
  AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
 )`

func backlogPlanActive(tx *sql.Tx, project string) (bool, error) {
	var active bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1"+owningBacklogPlan+" AND b.project_id=?)", project).Scan(&active)
	return active, err
}

func backlogChildCurrent(tx *sql.Tx, task string) (bool, bool, error) {
	var snapshot, issue string
	var preparation bool
	err := tx.QueryRow(`SELECT snapshot_id,issue_id,0 FROM backlog_snapshot_issues WHERE child_id=?
		UNION ALL SELECT snapshot_id,issue_id,1 FROM backlog_issue_preparations WHERE child_id=?`, task, task).Scan(&snapshot, &issue, &preparation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !ok {
		return true, ok, err
	}
	if preparation {
		return true, true, nil
	}

	var marker int
	if err = tx.QueryRow(`SELECT count(*) FROM backlog_distinct_scopes WHERE snapshot_id=? AND issue_id=?`, snapshot, issue).Scan(&marker); err != nil {
		return true, false, err
	}
	if marker != 0 {
		ok, err = backlogDistinctValid(tx, snapshot, issue)
	}
	return true, ok, err
}

type backlogScopeFulfillmentView struct {
	Decision             string `json:"decision"`
	ImplementationReport string `json:"implementation_report_id"`
	ValidationReport     string `json:"validation_report_id"`
	CriteriaDigest       string `json:"criteria_digest"`
	Attestation          string `json:"attestation"`
}

type backlogPlanViewItem struct {
	IssueID          string                       `json:"issue_id"`
	Revision         string                       `json:"revision"`
	Title            string                       `json:"title"`
	StateType        string                       `json:"state_type"`
	Disposition      string                       `json:"disposition"`
	Reason           string                       `json:"reason,omitempty"`
	WorkerID         string                       `json:"worker_id,omitempty"`
	OriginalWorkerID string                       `json:"original_worker_id,omitempty"`
	ChildID          string                       `json:"child_id,omitempty"`
	ChildStatus      string                       `json:"child_status,omitempty"`
	Preparation      *backlogPreparationView      `json:"preparation,omitempty"`
	Fulfillment      *backlogScopeFulfillmentView `json:"fulfillment,omitempty"`
	Dependencies     []string                     `json:"dependencies"`
}

func (s *Service) getBacklogSnapshot(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("id")
	var id, parent, status, grant string
	var staffingAuthorized bool
	err := s.db.QueryRow(`SELECT b.id,b.parent_id,b.status,b.grant_origin,EXISTS(SELECT 1 FROM snapshot_staffing_authorizations a WHERE a.snapshot_id=b.id) FROM backlog_snapshots b WHERE b.project_id=? ORDER BY b.rowid DESC LIMIT 1`, project).Scan(&id, &parent, &status, &grant, &staffingAuthorized)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Snapshot unavailable", 404)
		return
	}
	if err != nil {
		http.Error(w, "Snapshot unavailable", 500)
		return
	}
	items, err := backlogSnapshotItems(s.db, id, 512)
	if err != nil {
		http.Error(w, "Snapshot unavailable", 500)
		return
	}
	respond(w, http.StatusOK, map[string]any{"id": id, "parent_task_id": parent, "grant_origin": grant, "staffing_authorized": staffingAuthorized, "status": status, "items": items, "coverage": "operator-attested snapshot; no live Linear synchronization"})
}
