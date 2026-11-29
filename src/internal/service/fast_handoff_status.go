package service

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// fastHandoffStatus is captured in the claim transaction and persisted with the
// request, so recovery uses the same prompt as the original invocation.
func (s *Service) fastHandoffStatus(tx *sql.Tx, j *job, active map[string]bool) (string, error) {
	var stopped bool
	var goal string
	if err := tx.QueryRow(`SELECT p.stopped,COALESCE(g.status,'missing') FROM projects p LEFT JOIN project_goals g ON g.project_id=p.id WHERE p.id=? AND p.po_id=?`, j.Project, j.Agent).Scan(&stopped, &goal); err != nil {
		return "", err
	}
	capacity := s.opts.Concurrency
	err := tx.QueryRow(`SELECT capacity FROM concurrency_settings WHERE id=1`).Scan(&capacity)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	var holds, approvals int
	if err := tx.QueryRow(`SELECT (SELECT count(*) FROM task_holds h WHERE h.project_id=? AND h.status='active' AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=h.task_id)), (SELECT count(*) FROM approvals a WHERE a.project_id=? AND a.status='pending' AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='approval' AND r.id=a.id))`, j.Project, j.Project).Scan(&holds, &approvals); err != nil {
		return "", err
	}
	rows, err := tx.Query(`SELECT a.id,a.name,
		(SELECT count(*) FROM jobs j WHERE j.agent_id=a.id AND j.kind='work' AND j.status='pending' AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)),
		(SELECT count(*) FROM jobs j WHERE j.agent_id=a.id AND j.kind='work' AND j.status IN ('submitted','running') AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)),
		(SELECT count(*) FROM jobs j WHERE j.agent_id=a.id AND j.kind='work' AND j.status='uncertain' AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id))
		FROM agents a WHERE a.project_id=? AND a.role='worker' AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id) ORDER BY a.name,a.id`, j.Project)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	admission := "open"
	if stopped {
		admission = "stopped"
	}
	fmt.Fprintf(&b, "App-owned fast handoff dispatch snapshot v1 at %s (claim time; state can change before launch).\nProject admission: %s. Goal status: %s. Active task holds: %d; pending approvals: %d. These are scoped gates, not a project-wide prohibition.\n", time.Now().UTC().Format(time.RFC3339), admission, goal, holds, approvals)
	fmt.Fprintf(&b, "Scheduler active attempts before this claim: %d of configured capacity %d; this PO turn uses a slot.\n", len(active), capacity)
	b.WriteString("Prior conversation and service notices are historical; use this newer snapshot for the observed admission state. Preserve the authorized goal and its production restrictions. Uncertain work fences the affected worker/effect; it does not automatically pause every worker. Counts do not establish eligibility; existing workspace isolation, task, hold, approval, dependency, ownership and start gates remain authoritative.\nWorker recorded work jobs (pending, submitted/running, uncertain):\n")
	for rows.Next() {
		var id, name string
		var pending, running, uncertain int
		if err := rows.Scan(&id, &name, &pending, &running, &uncertain); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "- %q (%s): %d, %d, %d\n", name, id, pending, running, uncertain)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return b.String(), nil
}
