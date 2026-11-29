package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

type projectTeamReset struct {
	ID      string `json:"id"`
	Project string `json:"project_id"`
	OldPO   string `json:"old_po_id"`
	NewPO   string `json:"new_po_id"`
}

// resetProjectTeam uses the same operator transport as stop and approval.
// The service records the exact operator request instead of asking a model to
// interpret natural language as administrative authority.
func (s *Service) resetProjectTeam(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		OldPO string `json:"expected_po_id"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	project := r.PathValue("id")
	if !clientID.MatchString(body.ID) || !clientID.MatchString(body.OldPO) || !projectID.MatchString(project) {
		httpFailure(w, fmt.Errorf("%w: expected an exact project, request UUID and current PO UUID", errInvalid))
		return
	}
	result := projectTeamReset{ID: body.ID, Project: project, OldPO: body.OldPO}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.write(func(tx *sql.Tx) error {
		var prev projectTeamReset
		err := tx.QueryRow("SELECT project_id,old_po_id,new_po_id FROM project_team_resets WHERE request_id=?", body.ID).
			Scan(&prev.Project, &prev.OldPO, &prev.NewPO)
		if err == nil {
			if prev.Project != project || prev.OldPO != body.OldPO {
				return fmt.Errorf("%w: team reset request already used", errConflict)
			}
			result.NewPO = prev.NewPO
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var po agent
		var stopped bool
		err = tx.QueryRow(`SELECT p.stopped,a.id,a.name FROM projects p JOIN agents a
			ON a.id=p.po_id AND a.project_id=p.id AND a.role='po' WHERE p.id=?`, project).
			Scan(&stopped, &po.ID, &po.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: project or designated PO unavailable", errAbsent)
		}
		if err != nil {
			return err
		}
		if !stopped || po.ID != body.OldPO {
			return fmt.Errorf("%w: stop the exact project and verify its current PO", errConflict)
		}
		var busy bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j WHERE
			(j.project_id=? OR j.task_id IN (SELECT id FROM tasks WHERE project_id=?) OR j.agent_id IN (SELECT id FROM agents WHERE project_id=?))
			AND j.status IN ('pending','submitted','running')
			AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id))`, project, project, project).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return fmt.Errorf("%w: project still has active or pending jobs", errConflict)
		}
		var used bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE id=?)", body.ID).Scan(&used); err != nil {
			return err
		}
		if used {
			return fmt.Errorf("%w: team reset request ID already used", errConflict)
		}
		result.NewPO = newID()
		if err := addMessage(tx, body.ID, operator, root, "operator",
			fmt.Sprintf("Reset team for project %s with current PO %s.", project, body.OldPO), "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents VALUES(?,?,'po',?,?,?)", result.NewPO, po.Name, project, s.opts.POModel, s.opts.Effort); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq)
			SELECT ?,?,?,?,seq FROM messages WHERE id=?`, body.ID, project, body.OldPO, result.NewPO, body.ID); err != nil {
			return err
		}
		for _, part := range []struct {
			query string
			args  []any
		}{
			{"SELECT 'agent',id,? FROM agents WHERE project_id=? AND id<>?", []any{project, result.NewPO}},
			{"SELECT 'task',id,? FROM tasks WHERE project_id=?", []any{project}},
			{`SELECT 'job',id,? FROM jobs WHERE project_id=? OR task_id IN (SELECT id FROM tasks WHERE project_id=?) OR agent_id IN (SELECT id FROM agents WHERE project_id=?)`, []any{project, project, project}},
			{`SELECT 'approval',id,? FROM approvals WHERE project_id=? OR task_id IN (SELECT id FROM tasks WHERE project_id=?) OR requested_by IN (SELECT id FROM agents WHERE project_id=?)`, []any{project, project, project}},
		} {
			if _, err := tx.Exec("INSERT OR IGNORE INTO project_team_retired(kind,id,reset_id) "+part.query, append([]any{body.ID}, part.args...)...); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE projects SET po_id=? WHERE id=?", result.NewPO, project); err != nil {
			return err
		}
		// Keep the goal text and status. Grants for the previous PO belong
		// to that cohort, and a new operator grant needs a fresh revision.
		_, err = tx.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id=?", body.ID, project)
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	respond(w, http.StatusOK, result)
}

func requireCurrentRow(q interface{ QueryRow(string, ...any) *sql.Row }, kind, id string) error {
	if id == "" {
		return nil
	}
	var retired bool
	if err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM project_team_retired WHERE kind=? AND id=?)", kind, id).Scan(&retired); err != nil {
		return err
	}
	if retired {
		return fmt.Errorf("%w: %s belongs to a retired project team", errConflict, kind)
	}
	return nil
}

func (s *Service) writeCurrentRow(kind, id string, fn func(*sql.Tx) error) error {
	return s.write(func(tx *sql.Tx) error {
		if err := requireCurrentRow(tx, kind, id); err != nil {
			return err
		}
		return fn(tx)
	})
}

// A global Root turn can make project proposals even when its job has no
// project or task. Such a turn cannot act on a team appointed after its input.
func requireCurrentProjectSource(tx *sql.Tx, project, source string) error {
	var outdated bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=?
		AND NOT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.seq>r.operator_seq))`, project, source).Scan(&outdated); err != nil {
		return err
	}
	if outdated {
		return fmt.Errorf("%w: project team changed after the source message", errWorkflow)
	}
	return nil
}
