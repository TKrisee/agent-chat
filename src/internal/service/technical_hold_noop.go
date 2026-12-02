package service

import (
	"database/sql"
	"errors"

	"agentchat/src/internal/runtimeapi"
)

// fallbackAssessmentCurrent identifies the fallback from its clean actionless
// supervisor result; explicit Root investigation actions are left unchanged.
func (s *Service) fallbackAssessmentCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	var payload []byte
	err := tx.QueryRow(`SELECT supervisor.result FROM technical_hold_noop_assessments n JOIN local_hold_investigations i ON i.source_id=n.source_id JOIN task_local_supervisions x ON x.source_id=i.supervisor_source_id AND x.hold_job_id=i.hold_job_id JOIN jobs supervisor ON supervisor.source_id=x.source_id AND supervisor.agent_id='root' AND supervisor.kind='task_blocked' AND supervisor.status='completed' AND COALESCE(supervisor.diagnostic,'')='' WHERE i.source_id=?`, j.Source).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	result, err := decodePersistedResult(payload)
	if err != nil {
		return false, false, err
	}
	if len(result.Actions) != 0 || len(result.Attachments) != 0 {
		return false, false, nil
	}
	var valid bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_hold_investigations i JOIN task_local_supervisions x ON x.source_id=i.supervisor_source_id AND x.hold_job_id=i.hold_job_id AND x.recovery_task_id IS NULL
	 JOIN po_technical_holds th ON th.job_id=i.hold_job_id JOIN task_holds h ON h.job_id=th.job_id AND h.status='active'
	 JOIN jobs held ON held.id=h.job_id AND held.status='completed' AND COALESCE(held.diagnostic,'')=''
	 JOIN tasks t ON t.id=h.task_id AND t.project_id=h.project_id AND t.owner_id=h.po_id AND t.status='blocked'
	 JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
	 JOIN agents a ON a.id=h.po_id AND a.project_id=p.id AND a.role='po'
	 JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=a.id AND d.assignment_id=h.assignment_id
	 JOIN task_origins o ON o.task_id=t.id AND o.message_id=d.origin_id
	 WHERE i.source_id=? AND i.assessment_id IS NULL AND h.task_id=? AND p.id=? AND a.id=?
	 AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=d.goal_status
	 AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=d.goal_revision
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id IN (h.job_id,d.root_job_id)))
	 AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending')
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=a.id AND other.status='uncertain' AND NOT `+localHoldReadOnlyJob+`)
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>? AND other.status IN ('pending','submitted','running','uncertain') AND NOT `+localHoldReadOnlyUncertain+`))`, j.Source, j.Task, j.Project, j.Agent, j.ID).Scan(&valid)
	if err != nil || !valid {
		return true, valid, err
	}
	var hold string
	if err = tx.QueryRow(`SELECT hold_job_id FROM local_hold_investigations WHERE source_id=?`, j.Source).Scan(&hold); err != nil {
		return true, false, err
	}
	private, err := fallbackHoldPrivate(tx, hold, j.Agent)
	return true, !private, err
}

func fallbackHoldPrivate(tx *sql.Tx, hold, po string) (bool, error) {
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, hold))
	if err != nil {
		return false, err
	}
	if err = raw.decodeRequest(); err != nil {
		return false, err
	}
	owner, err := getAgent(tx, po)
	if err != nil {
		return false, err
	}
	return poHasPrivateOperatorInput(tx, raw.job, owner)
}

// reconcileTechnicalHoldNoops turns a clean, actionless supervisor result into
// one assessment of the same explicitly technical hold. It never replays Root.
func (s *Service) reconcileTechnicalHoldNoops(tx *sql.Tx, project string) error {
	type candidate struct {
		j        job
		result   []byte
		hold, po string
	}
	items, err := querySlice(tx, `SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.result,h.job_id,h.po_id
	 FROM task_local_supervisions x JOIN task_holds h ON h.job_id=x.hold_job_id AND h.status='active'
	 JOIN po_technical_holds th ON th.job_id=h.job_id
	 JOIN jobs held ON held.id=h.job_id AND held.status='completed' AND COALESCE(held.diagnostic,'')=''
	 JOIN tasks t ON t.id=h.task_id AND t.project_id=h.project_id AND t.owner_id=h.po_id AND t.status='blocked'
	 JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
	 JOIN agents a ON a.id=h.po_id AND a.project_id=p.id AND a.role='po'
	 JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=h.po_id AND d.assignment_id=h.assignment_id
	 JOIN task_origins o ON o.task_id=t.id AND o.message_id=d.origin_id
	 JOIN jobs j ON j.source_id=x.source_id AND j.agent_id='root' AND j.kind='task_blocked' AND j.project_id=p.id AND j.task_id=t.id AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
	 WHERE (?='' OR p.id=?) AND x.recovery_task_id IS NULL
	 AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=d.goal_status
	 AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=d.goal_revision
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id IN (h.job_id,d.root_job_id)))
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=a.id AND other.status='uncertain' AND NOT `+localHoldReadOnlyJob+`)
	 AND NOT EXISTS(SELECT 1 FROM local_hold_investigations i WHERE i.hold_job_id=h.job_id)
	 AND NOT EXISTS(SELECT 1 FROM po_technical_hold_reviews r WHERE r.hold_job_id=h.job_id)
	 AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>j.id AND other.status IN ('pending','submitted','running','uncertain') AND NOT `+localHoldReadOnlyUncertain+`) ORDER BY j.rowid`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.j.ID, &c.j.Agent, &c.j.Project, &c.j.Task, &c.j.Source, &c.result, &c.hold, &c.po)
		return c, err
	}, project, project)
	if err != nil {
		return err
	}
	for _, c := range items {
		result, e := decodePersistedResult(c.result)
		if e != nil || len(result.Actions) != 0 || len(result.Attachments) != 0 {
			continue
		}
		private, e := fallbackHoldPrivate(tx, c.hold, c.po)
		if e != nil {
			return e
		}
		if private {
			continue
		}
		c.j.Kind = "task_blocked"
		c.j.Request.LocalHoldSupervisor = true
		if _, e = tx.Exec(`SAVEPOINT noop_assessment_candidate`); e != nil {
			return e
		}
		if e = s.createLocalHoldInvestigation(tx, agent{ID: root}, c.j, runtimeapi.Action{Type: "investigate_hold", Project: c.j.Project, Task: c.j.Task, Body: "Assess this exact technical hold and its authorized context. Identify an executable alternative or the precise decision genuinely requiring the operator; preserve the hold and all existing boundaries."}, true); e != nil {
			if !errors.Is(e, errWorkflow) && !errors.Is(e, errPersistentReservation) {
				return e
			}
			if _, e = tx.Exec(`ROLLBACK TO noop_assessment_candidate`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE noop_assessment_candidate`); e != nil {
				return e
			}
			continue
		}
		if _, e = tx.Exec(`INSERT INTO technical_hold_noop_assessments(source_id) SELECT source_id FROM local_hold_investigations WHERE supervisor_source_id=?`, c.j.Source); e != nil {
			return e
		}
		if _, e = tx.Exec(`RELEASE noop_assessment_candidate`); e != nil {
			return e
		}
	}
	return nil
}
