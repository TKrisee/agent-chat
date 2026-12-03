package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// A classified task-local hold can wake a separate authorized assignment even
// when a project has never had a goal. This authority never grants new work.
const independentGoalCurrent = `(
    (g.status='active' AND w.goal_revision<>'' AND r.revision=w.goal_revision)
    OR (w.goal_revision='' AND g.project_id IS NULL AND r.project_id IS NULL
        AND EXISTS(SELECT 1 FROM task_holds h JOIN task_local_holds l ON l.job_id=h.job_id
            WHERE h.job_id=w.source_job_id AND h.status='active'))
)`

// recordIndependentParentSource records only an actual settled blocked/hold
// transition. It never treats an active goal alone as a work grant.
func (s *Service) recordIndependentParentSource(tx *sql.Tx, jobID string) error {
	_, err := tx.Exec(`INSERT INTO independent_parent_wakes(source_job_id,source_task_id,project_id,po_id,goal_revision,outcome)
 SELECT j.id,COALESCE(i.parent_task_id,t.id),p.id,p.po_id,COALESCE(r.revision,''),'pending' FROM jobs j JOIN agents a ON a.id=j.agent_id AND a.role IN ('po','worker') AND a.project_id=j.project_id JOIN tasks t ON t.id=j.task_id AND t.project_id=j.project_id AND t.status='blocked' LEFT JOIN po_work_items i ON i.child_task_id=t.id JOIN projects p ON p.id=j.project_id JOIN tasks parent ON parent.id=COALESCE(i.parent_task_id,t.id) AND parent.project_id=p.id AND parent.owner_id=p.po_id LEFT JOIN project_goals g ON g.project_id=p.id LEFT JOIN project_goal_revisions r ON r.project_id=p.id
 WHERE ((g.status='active' AND r.revision IS NOT NULL) OR (g.project_id IS NULL AND r.project_id IS NULL AND EXISTS(SELECT 1 FROM task_holds h JOIN task_local_holds l ON l.job_id=h.job_id WHERE h.job_id=j.id AND h.status='active'))) AND j.id=? AND j.kind IN ('work','review','assignment','po_continue','po_followup') AND (j.status='uncertain' OR (j.status='completed' AND (COALESCE(j.diagnostic,'') LIKE 'invalid runtime result:%' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.job_id=j.id AND h.status='active')))) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='job' AND x.id=j.id) OR (x.kind='task' AND x.id=t.id) OR (x.kind='agent' AND x.id IN (j.agent_id,p.po_id))) ON CONFLICT(source_job_id) DO NOTHING`, jobID)
	if err != nil {
		return err
	}
	return nil
}

func (s *Service) tryDispatchIndependentParent(tx *sql.Tx, id string) error {
	if _, err := tx.Exec(`SAVEPOINT independent_dispatch`); err != nil {
		return err
	}
	if err := s.dispatchIndependentParent(tx, id); err != nil {
		if _, rollbackErr := tx.Exec(`ROLLBACK TO independent_dispatch`); rollbackErr != nil {
			return rollbackErr
		}
		log.Printf("independent parent wake deferred: %v", err)
	}
	_, err := tx.Exec(`RELEASE independent_dispatch`)
	return err
}

func (s *Service) dispatchIndependentParent(tx *sql.Tx, jobID string) error {
	var project, po, revision, sourceTask, sourceKind string
	var active bool
	err := tx.QueryRow(`SELECT w.project_id,w.po_id,w.goal_revision,w.source_task_id,source.kind,EXISTS(SELECT 1 FROM projects p LEFT JOIN project_goals g ON g.project_id=p.id LEFT JOIN project_goal_revisions r ON r.project_id=p.id WHERE p.id=w.project_id AND p.po_id=w.po_id AND p.stopped=0 AND `+independentGoalCurrent+`) FROM independent_parent_wakes w JOIN jobs source ON source.id=w.source_job_id WHERE w.source_job_id=? AND w.outcome='pending' AND w.wake_source_id IS NULL`, jobID).Scan(&project, &po, &revision, &sourceTask, &sourceKind, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !active {
		var paused int
		if err = tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes w JOIN projects p ON p.id=w.project_id AND p.po_id=w.po_id LEFT JOIN project_goals g ON g.project_id=p.id LEFT JOIN project_goal_revisions r ON r.project_id=p.id WHERE w.source_job_id=? AND p.stopped=1 AND `+independentGoalCurrent, jobID).Scan(&paused); err != nil {
			return err
		}
		if paused != 0 {
			return nil
		}
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	var sourceCurrent int
	fromAssessment := sourceKind == runtimeapi.LocalHoldAnswerAssessmentKind
	if fromAssessment {
		current, err := independentProductAssessmentCurrent(tx, jobID, sourceTask, project, po)
		if err != nil {
			return err
		}
		if current {
			sourceCurrent = 1
		}
	} else {
		if err = tx.QueryRow(`SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id AND t.project_id=j.project_id AND t.status='blocked' WHERE j.id=? AND j.project_id=? AND (j.status='uncertain' OR (j.status='completed' AND (COALESCE(j.diagnostic,'') LIKE 'invalid runtime result:%' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.job_id=j.id AND h.status='active'))))`, jobID, project).Scan(&sourceCurrent); err != nil {
			return err
		}
	}
	if sourceCurrent != 1 {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	// No blocked-source text or private history is carried into another parent.
	type target struct{ task, assignment, trigger string }
	candidates, err := querySlice(tx, `SELECT t.id FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id JOIN task_origins o ON o.task_id=t.id JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id=? WHERE t.project_id=? AND t.owner_id=? AND t.id<>? AND t.status='assigned' AND NOT EXISTS(SELECT 1 FROM po_work_items WHERE child_task_id=t.id) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending') AND NOT EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=t.id AND q.status IN ('pending','submitted','running','uncertain')) AND (?<>'' OR NOT EXISTS(SELECT 1 FROM independent_parent_wakes previous WHERE previous.target_task_id=t.id AND previous.outcome='po' AND previous.goal_revision='')) ORDER BY t.rowid`, func(r *sql.Rows) (string, error) { var id string; e := r.Scan(&id); return id, e }, directRoom(operator, root), project, po, sourceTask, revision)
	if err != nil {
		return err
	}
	var selected target
	for _, task := range candidates {
		var n int
		var assignment, trigger string
		err = tx.QueryRow(`SELECT count(*),COALESCE(min(m.id),'') FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.task_id=? AND j.project_id=? AND j.agent_id=? AND j.kind='assignment' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND m.sender='root' AND m.recipient=? AND m.role='root' AND m.project_id=j.project_id AND m.task_id=j.task_id AND m.room_id=? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id)`, task, project, po, po, directRoom(root, po)).Scan(&n, &assignment)
		if err != nil {
			return err
		}
		if n != 1 {
			continue
		}
		err = tx.QueryRow(`SELECT j.id FROM jobs j WHERE j.task_id=? AND j.project_id=? AND j.agent_id=? AND j.kind IN ('assignment','po_continue','po_followup') AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id) AND (?='' OR NOT EXISTS(SELECT 1 FROM po_followups f WHERE f.trigger_id=j.id AND f.phase='assigned' AND f.ordinal=1)) ORDER BY j.rowid DESC LIMIT 1`, task, project, po, revision).Scan(&trigger)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if revision == "" {
			// The latest turn is the only one with current evidence. An
			// earlier trigger cannot get around a settled blocked-only plan.
			var alreadyAssessed bool
			err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_followups f WHERE f.trigger_id=? AND f.phase='assigned' AND f.ordinal=1)
                OR (EXISTS(SELECT 1 FROM po_assignment_plan_rows WHERE plan_job_id=? AND status='blocked')
                    AND NOT EXISTS(SELECT 1 FROM po_assignment_plan_rows WHERE plan_job_id=? AND status<>'blocked'))`,
				trigger, trigger, trigger).Scan(&alreadyAssessed)
			if err != nil {
				return err
			}
			if alreadyAssessed {
				continue
			}
		}
		selected = target{task, assignment, trigger}
		break
	}
	if selected.task != "" {
		source := newID()
		if err = addMessage(tx, source, "service", po, "system", "Review this existing authorized assignment for independent ready work. Do not repeat work or bypass holds, approvals, stops or uncertain effects.", project, selected.task); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO independent_parent_wakes(source_job_id,source_task_id,project_id,po_id,goal_revision,target_task_id,assignment_id,trigger_job_id,wake_source_id,outcome) VALUES(?,?,?,?,?,?,?,?,?,'po') ON CONFLICT(source_job_id) DO UPDATE SET target_task_id=excluded.target_task_id,assignment_id=excluded.assignment_id,trigger_job_id=excluded.trigger_job_id,wake_source_id=excluded.wake_source_id,outcome='po' WHERE independent_parent_wakes.outcome='pending' AND independent_parent_wakes.wake_source_id IS NULL`, jobID, sourceTask, project, po, revision, selected.task, selected.assignment, selected.trigger, source); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, source, selected.trigger, selected.assignment); err != nil {
			return err
		}
		owner, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		return s.enqueue(tx, owner, project, selected.task, source, "po_followup", "Consider only this existing assignment. Dispatch independently ready work through normal gates; do not repeat prior work or change other task holds.")
	}
	if fromAssessment {
		// An answer can wake a distinct existing assignment only. A new
		// delegation requires its own authority and triggering event.
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable',root_disposition='no distinct authorized PO assignment ready' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	if revision == "" {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	activePlan, err := backlogPlanActive(tx, project)
	if err != nil {
		return err
	}
	if activePlan {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable',root_disposition='current backlog plan owns ready admission' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	var origin, scope string
	var rootAttempted bool
	if err = tx.QueryRow(`SELECT root_attempted FROM independent_parent_wakes WHERE source_job_id=?`, jobID).Scan(&rootAttempted); err != nil {
		return err
	}
	if rootAttempted {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	err = tx.QueryRow(`SELECT a.origin_id,a.scope FROM authorized_root_backlog_intakes a JOIN projects p ON p.id=a.project_id AND p.stopped=0 WHERE a.project_id=? AND a.po_id=?`, project, po).Scan(&origin, &scope)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	if err != nil {
		return err
	}
	// A fallback-created successor is not a new grant to repeat the same
	// assessment. Walk only durable successor links under this exact authority.
	inherited, err := independentInheritedGrant(tx, sourceTask, project, po, revision, origin)
	if err != nil {
		return err
	}
	if inherited {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='unavailable',root_disposition='existing backlog grant already produced this successor; fresh authority required' WHERE source_job_id=? AND outcome='pending'`, jobID)
		return err
	}
	source := newID()
	if err = addMessage(tx, source, "service", root, "system", "Assess one distinct ready assignment within the exact existing backlog grant; do not repeat blocked or uncertain work.", project, ""); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE independent_parent_wakes SET grant_origin=?,wake_source_id=?,outcome='root',root_attempted=1 WHERE source_job_id=? AND outcome='pending' AND wake_source_id IS NULL AND root_attempted=0`, origin, source, jobID); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	if err = s.enqueue(tx, manager, project, "", source, "root_independent_backlog", fmt.Sprintf("Use only the exact operator-authorized backlog scope: %q. Choose at most one distinct ready assignment, or defer. Preserve every hold, stop and uncertain effect. Do not repeat work or propose issues reserved by a saved backlog plan.", scope)); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_job_id=(SELECT id FROM jobs WHERE source_id=? AND agent_id='root' AND kind='root_independent_backlog') WHERE source_job_id=?`, source, jobID)
	return err
}

func independentInheritedGrant(tx *sql.Tx, task, project, po, revision, origin string) (bool, error) {
	var n int
	err := tx.QueryRow(`WITH RECURSIVE ancestors(task_id) AS (SELECT ? UNION SELECT w.source_task_id FROM independent_parent_wakes w JOIN ancestors a ON w.next_task_id=a.task_id WHERE w.project_id=? AND w.po_id=? AND w.goal_revision=? AND w.grant_origin=?) SELECT count(*) FROM independent_parent_wakes w JOIN ancestors a ON w.next_task_id=a.task_id WHERE w.project_id=? AND w.po_id=? AND w.goal_revision=? AND w.grant_origin=?`, task, project, po, revision, origin, project, po, revision, origin).Scan(&n)
	return n != 0, err
}

func independentQueuedInheritedGrant(tx *sql.Tx, source string) (bool, error) {
	var task, project, po, revision, origin string
	if err := tx.QueryRow(`SELECT source_task_id,project_id,po_id,goal_revision,grant_origin FROM independent_parent_wakes WHERE wake_source_id=? AND outcome='root'`, source).Scan(&task, &project, &po, &revision, &origin); err != nil {
		return false, err
	}
	return independentInheritedGrant(tx, task, project, po, revision, origin)
}

func (s *Service) applyIndependentBacklog(tx *sql.Tx, a agent, j job, result runtimeapi.Result, files []attachmentData) error {
	if a.ID != root || j.Task != "" || len(result.Actions) > 1 || len(files) != 0 || len(result.Attachments) != 0 {
		return fmt.Errorf("%w: invalid independent backlog assessment", errWorkflow)
	}
	var origin, po string
	err := tx.QueryRow(`SELECT w.grant_origin,w.po_id FROM independent_parent_wakes w JOIN authorized_root_backlog_intakes a ON a.origin_id=w.grant_origin AND a.project_id=w.project_id AND a.po_id=w.po_id JOIN projects p ON p.id=w.project_id AND p.stopped=0 WHERE w.wake_source_id=? AND w.project_id=? AND w.outcome='root' AND w.next_task_id IS NULL`, j.Source, j.Project).Scan(&origin, &po)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: independent backlog authorization changed", errWorkflow)
	}
	if err != nil {
		return err
	}
	ready, err := independentTargetAvailable(tx, j.Source)
	if err != nil {
		return err
	}
	if ready {
		var sourceJob string
		if err = tx.QueryRow(`SELECT source_job_id FROM independent_parent_wakes WHERE wake_source_id=? AND outcome='root'`, j.Source).Scan(&sourceJob); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE independent_parent_wakes SET outcome='pending',wake_source_id=NULL,grant_origin=NULL,root_disposition='existing assignment became ready; delegation not applied' WHERE source_job_id=? AND outcome='root' AND next_task_id IS NULL`, sourceJob); err != nil {
			return err
		}
		if err = addMessage(tx, newID(), "service", root, "system", "An existing authorized assignment became ready during the assessment; the proposed new delegation was not applied.", j.Project, ""); err != nil {
			return err
		}
		return s.tryDispatchIndependentParent(tx, sourceJob)
	}
	activePlan, err := backlogPlanActive(tx, j.Project)
	if err != nil {
		return err
	}
	if activePlan {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_disposition='current backlog plan owns ready admission' WHERE wake_source_id=? AND outcome='root'`, j.Source)
		return err
	}
	inherited, err := independentQueuedInheritedGrant(tx, j.Source)
	if err != nil {
		return err
	}
	if inherited {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_disposition='existing backlog grant already produced this successor; fresh authority required' WHERE wake_source_id=? AND outcome='root'`, j.Source)
		return err
	}
	if len(result.Actions) == 0 {
		_, err = tx.Exec(`UPDATE independent_parent_wakes SET root_disposition='no ready assignment' WHERE wake_source_id=? AND outcome='root'`, j.Source)
		return err
	}
	action := result.Actions[0]
	if action.Type != "delegate" || action.Project != j.Project || (action.Recipient != "" && action.Recipient != po) || action.Task != "" || strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" {
		return fmt.Errorf("%w: independent backlog requires one same-project delegation", errWorkflow)
	}
	if err = validateBacklogTitle(tx, j.Project, action.Title, ""); err != nil {
		return err
	}
	if err := guardBacklogReservations(tx, j.Project, action); err != nil {
		return err
	}
	delegation := j
	delegation.Source = origin
	if err = s.rootAssignment(tx, a, delegation, action); err != nil {
		return err
	}
	var task string
	if err = tx.QueryRow(`SELECT id FROM tasks WHERE project_id=? AND title=? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=tasks.id)`, j.Project, action.Title).Scan(&task); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE independent_parent_wakes SET next_task_id=?,root_disposition='delegation applied' WHERE wake_source_id=? AND next_task_id IS NULL`, task, j.Source)
	return err
}

// independentWakeValid rechecks both the durable source transition and the
// separately authorized destination at claim, native start and result commit.
func independentWakeValid(tx *sql.Tx, j job) (bool, bool, error) {
	var kind, sourceID, sourceTask, sourceKind, po string
	err := tx.QueryRow(`SELECT w.outcome,w.source_job_id,w.source_task_id,source.kind,w.po_id
		FROM independent_parent_wakes w JOIN jobs source ON source.id=w.source_job_id WHERE w.wake_source_id=?`, j.Source).
		Scan(&kind, &sourceID, &sourceTask, &sourceKind, &po)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if (kind != "po" || j.Kind != "po_followup") && (kind != "root" || j.Kind != "root_independent_backlog") {
		return true, false, nil
	}
	fromAssessment := sourceKind == runtimeapi.LocalHoldAnswerAssessmentKind
	if fromAssessment {
		if kind != "po" {
			return true, false, nil
		}
		current, err := independentProductAssessmentCurrent(tx, sourceID, sourceTask, j.Project, po)
		if err != nil || !current {
			return true, false, err
		}
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes w JOIN jobs source ON source.id=w.source_job_id JOIN tasks blocked ON blocked.id=source.task_id AND blocked.project_id=w.project_id AND blocked.status='blocked' JOIN agents actor ON actor.id=source.agent_id AND actor.project_id=w.project_id AND actor.role IN ('po','worker') JOIN tasks parent ON parent.id=w.source_task_id AND parent.project_id=w.project_id AND parent.owner_id=w.po_id AND (parent.id=blocked.id OR EXISTS(SELECT 1 FROM po_work_items i WHERE i.parent_task_id=parent.id AND i.child_task_id=blocked.id)) JOIN projects p ON p.id=w.project_id AND p.po_id=w.po_id AND p.stopped=0 LEFT JOIN project_goals g ON g.project_id=p.id LEFT JOIN project_goal_revisions r ON r.project_id=p.id WHERE w.wake_source_id=? AND w.project_id=? AND `+independentGoalCurrent+` AND (? OR source.status='uncertain' OR (source.status='completed' AND (COALESCE(source.diagnostic,'') LIKE 'invalid runtime result:%' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.job_id=source.id AND h.status='active')))) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='job' AND x.id=source.id) OR (x.kind='task' AND x.id=blocked.id) OR (x.kind='agent' AND x.id IN (w.po_id,source.agent_id)))`, j.Source, j.Project, fromAssessment).Scan(&n)
	if err != nil || n != 1 {
		return true, false, err
	}
	if kind == "root" {
		err = tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes w JOIN authorized_root_backlog_intakes a ON a.origin_id=w.grant_origin AND a.project_id=w.project_id AND a.po_id=w.po_id JOIN messages wake ON wake.id=w.wake_source_id AND wake.sender='service' AND wake.recipient='root' AND wake.role='system' AND wake.project_id=w.project_id AND wake.task_id IS NULL WHERE w.wake_source_id=? AND w.outcome='root' AND w.goal_revision<>'' AND w.next_task_id IS NULL AND ?='root' AND ?=''`, j.Source, j.Agent, j.Task).Scan(&n)
		return true, n == 1, err
	}
	err = tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes w JOIN tasks t ON t.id=w.target_task_id AND t.project_id=w.project_id AND t.owner_id=w.po_id AND t.status='assigned' JOIN messages m ON m.id=w.assignment_id AND m.sender='root' AND m.recipient=w.po_id AND m.role='root' AND m.task_id=t.id AND m.project_id=t.project_id AND m.room_id=? JOIN jobs assignment ON assignment.source_id=m.id AND assignment.task_id=t.id AND assignment.project_id=t.project_id AND assignment.agent_id=w.po_id AND assignment.kind='assignment' AND assignment.status='completed' AND COALESCE(assignment.diagnostic,'')='' JOIN jobs trigger ON trigger.id=w.trigger_job_id AND trigger.task_id=t.id AND trigger.project_id=t.project_id AND trigger.agent_id=w.po_id AND trigger.status='completed' AND COALESCE(trigger.diagnostic,'')='' JOIN po_followups follow ON follow.source_id=w.wake_source_id AND follow.trigger_id=w.trigger_job_id AND follow.assignment_id=w.assignment_id AND follow.phase='assigned' JOIN messages wake ON wake.id=w.wake_source_id AND wake.sender='service' AND wake.role='system' AND wake.recipient=w.po_id AND wake.project_id=w.project_id AND wake.task_id=t.id JOIN task_origins o ON o.task_id=t.id JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id=? WHERE w.wake_source_id=? AND w.target_task_id=? AND w.source_task_id<>w.target_task_id AND w.po_id=? AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending') AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>? AND other.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=t.id) OR (x.kind='job' AND x.id IN (assignment.id,trigger.id)))`, directRoom(root, j.Agent), directRoom(operator, root), j.Source, j.Task, j.Agent, j.ID).Scan(&n)
	return true, n == 1, err
}

// independentTargetAvailable mirrors destination selection for a Root fallback
// before native launch; a newly ready existing assignment takes precedence.
func independentTargetAvailable(tx *sql.Tx, source string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM independent_parent_wakes w JOIN tasks t ON t.project_id=w.project_id AND t.owner_id=w.po_id AND t.status='assigned' AND t.id<>w.source_task_id JOIN task_origins o ON o.task_id=t.id JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root' WHERE w.wake_source_id=? AND w.outcome='root' AND NOT EXISTS(SELECT 1 FROM po_work_items WHERE child_task_id=t.id) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending') AND NOT EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=t.id AND q.status IN ('pending','submitted','running','uncertain')) AND (SELECT count(*) FROM jobs a JOIN messages m ON m.id=a.source_id WHERE a.task_id=t.id AND a.project_id=t.project_id AND a.agent_id=w.po_id AND a.kind='assignment' AND a.status='completed' AND COALESCE(a.diagnostic,'')='' AND m.sender='root' AND m.recipient=w.po_id AND m.role='root' AND m.project_id=t.project_id AND m.task_id=t.id AND m.room_id=('dm:'||CASE WHEN 'root'<w.po_id THEN 'root:'||w.po_id ELSE w.po_id||':root' END) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=a.id))=1 AND EXISTS(SELECT 1 FROM jobs triggerJob WHERE triggerJob.task_id=t.id AND triggerJob.project_id=t.project_id AND triggerJob.agent_id=w.po_id AND triggerJob.kind IN ('assignment','po_continue','po_followup') AND triggerJob.status='completed' AND COALESCE(triggerJob.diagnostic,'')='' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=triggerJob.id) AND NOT EXISTS(SELECT 1 FROM po_followups f WHERE f.trigger_id=triggerJob.id AND f.phase='assigned' AND f.ordinal=1))`, source).Scan(&n)
	return n > 0, err
}
