package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// initializeTaskRetirementSchema keeps the original reset markers and lets a
// separate operator decision retire a task through the same workflow guards.
func initializeTaskRetirementSchema(tx *sql.Tx) error {
	var exists, oldResetOnly, current bool
	err := tx.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='project_team_retired'),
		EXISTS(SELECT 1 FROM pragma_table_info('project_team_retired') WHERE name='reset_id' AND "notnull"=1),
		EXISTS(SELECT 1 FROM pragma_table_info('project_team_retired') WHERE name='staffing_archive_id')`).Scan(&exists, &oldResetOnly, &current)
	if err != nil {
		return err
	}
	if !exists || current {
		_, err = tx.Exec(schema)
		return err
	}
	if _, err = tx.Exec(`ALTER TABLE project_team_retired RENAME TO project_team_retired_legacy`); err != nil {
		return err
	}
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	columns := "kind,id,reset_id,task_retirement_id"
	if oldResetOnly {
		columns = "kind,id,reset_id"
	}
	_, err = tx.Exec(`INSERT INTO project_team_retired(` + columns + `)
		SELECT ` + columns + ` FROM project_team_retired_legacy;
		DROP TABLE project_team_retired_legacy;`)
	return err
}

func (s *Service) operatorRetireTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID           string `json:"id"`
		Project      string `json:"project_id"`
		UncertainJob string `json:"uncertain_job_id"`
		KeepFence    bool   `json:"keep_uncertain_fence"`
		Note         string `json:"note"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	task := r.PathValue("id")
	body.Note = strings.TrimSpace(body.Note)
	if !clientID.MatchString(task) || !clientID.MatchString(body.ID) || !clientID.MatchString(body.UncertainJob) ||
		!projectID.MatchString(body.Project) || !body.KeepFence || body.Note == "" || len(body.Note) > 4096 || !utf8.ValidString(body.Note) {
		httpFailure(w, fmt.Errorf("%w: expected task, project, request and uncertain job IDs, a note, and explicit fence retention", errInvalid))
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.write(func(tx *sql.Tx) error {
		var priorTask, project, job, note string
		err := tx.QueryRow(`SELECT r.task_id,t.project_id,r.uncertain_job_id,r.note
			FROM operator_task_retirements r JOIN tasks t ON t.id=r.task_id WHERE r.request_id=?`, body.ID).
			Scan(&priorTask, &project, &job, &note)
		if err == nil {
			if priorTask == task && project == body.Project && job == body.UncertainJob && note == body.Note {
				return nil
			}
			return fmt.Errorf("%w: task retirement request already used", errConflict)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		allowed, err := taskRetirementEligible(tx, task, body.Project, body.UncertainJob)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: exact blocked task and uncertain PO job are no longer eligible for retirement", errConflict)
		}
		var used bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id=?)`, body.ID).Scan(&used); err != nil {
			return err
		}
		if used {
			return fmt.Errorf("%w: task retirement request ID already used", errConflict)
		}
		if err := addMessage(tx, body.ID, operator, root, "operator", body.Note, body.Project, task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO operator_task_retirements(request_id,task_id,uncertain_job_id,note,retired_at)
			VALUES(?,?,?,?,?)`, body.ID, task, body.UncertainJob, body.Note, now()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_team_retired(kind,id,task_retirement_id) VALUES('task',?,?)`, task, body.ID); err != nil {
			return err
		}
		if err := settlePendingLocalHoldReadOnlyJobs(tx, body.Project, task); err != nil {
			return err
		}
		return operatorRootNotice(tx, body.Project, task,
			"Task "+task+" was retired. Project owner job "+body.UncertainJob+" remains uncertain and its workspace stays fenced. A separate uncertain-job review becomes available when an eligible, distinct continuation is pending for the same project owner.")
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]string{"id": body.ID, "task_id": task, "project_id": body.Project,
		"uncertain_job_id": body.UncertainJob, "status": "retired"})
}

func taskRetirementEligible(tx *sql.Tx, task, project, uncertainJob string) (bool, error) {
	var diagnostic string
	err := tx.QueryRow(`SELECT COALESCE(j.diagnostic,'') FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id
		JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
		JOIN jobs j ON j.id=? AND j.task_id=t.id AND j.project_id=p.id AND j.agent_id=p.po_id
		WHERE t.id=? AND p.id=? AND t.status='blocked' AND j.kind='po_followup' AND j.status='uncertain'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE
			(r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id=j.id))
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>j.id
			AND (other.rowid>j.rowid OR other.status IN ('pending','submitted','running','uncertain'))
			AND NOT `+localHoldReadOnlyJob+`)
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM po_work_dependencies d WHERE d.prerequisite_task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id
			WHERE i.parent_task_id=t.id AND (child.status<>'completed' OR EXISTS(
				SELECT 1 FROM jobs work WHERE work.task_id=child.id AND work.status IN ('pending','submitted','running','uncertain'))))
	`, uncertainJob, task, project).Scan(&diagnostic)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	_, rejected := preApplyRejections[diagnostic]
	return rejected, err
}
