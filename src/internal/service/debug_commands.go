package service

import (
	"database/sql"
	"net/http"
	"regexp"
	"strconv"
)

const debugCommandJobLimit = 40

var debugAgentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// Match jobTiming: jobs retired by a team reset are hidden, while staffing
// archives retain readable timing evidence for explicit job IDs.
const debugVisibleJob = `NOT EXISTS(SELECT 1 FROM project_team_retired retired
	WHERE retired.kind='job' AND retired.id=j.id AND retired.staffing_archive_id IS NULL)`

type debugCommandAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type debugCommandJob struct {
	Position   int64  `json:"-"`
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	TaskTitle  string `json:"task_title,omitempty"`
	EnqueuedAt *int64 `json:"enqueued_at"`
}

func (s *Service) debugCommandJobs(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if !query.Has("project_id") || len(query["project_id"]) != 1 || len(query["agent_id"]) > 1 || len(query["before"]) > 1 {
		httpFailure(w, errInvalid)
		return
	}
	project, agent, before := query.Get("project_id"), query.Get("agent_id"), query.Get("before")
	if (project != "" && !projectID.MatchString(project)) || (agent != "" && !debugAgentID.MatchString(agent)) || (project == "" && agent != "" && agent != root) {
		httpFailure(w, errInvalid)
		return
	}
	var cursor int64
	if before != "" {
		var err error
		cursor, err = strconv.ParseInt(before, 10, 64)
		if err != nil || cursor <= 0 || agent == "" {
			httpFailure(w, errInvalid)
			return
		}
	}
	tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		httpFailure(w, err)
		return
	}
	defer tx.Rollback()
	if project != "" {
		var exists bool
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM projects WHERE id=?)", project).Scan(&exists)
		if err != nil {
			httpFailure(w, err)
			return
		}
		if !exists {
			httpFailure(w, errAbsent)
			return
		}
	}
	if agent == "" {
		agents, err := querySlice(tx, `SELECT a.id,a.name FROM agents a
		WHERE a.id='root' OR (?<>'' AND ((a.project_id=? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id))
		OR EXISTS(SELECT 1 FROM jobs j WHERE j.project_id=? AND j.agent_id=a.id AND `+debugVisibleJob+`
			AND EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=j.id))))
		ORDER BY (a.id<>'root'), a.name COLLATE NOCASE,a.id`, func(row *sql.Rows) (debugCommandAgent, error) {
			var v debugCommandAgent
			err := row.Scan(&v.ID, &v.Name)
			return v, err
		}, project, project, project)
		if err != nil {
			httpFailure(w, err)
			return
		}
		if agents == nil {
			agents = []debugCommandAgent{}
		}
		respond(w, http.StatusOK, struct {
			Agents []debugCommandAgent `json:"agents"`
		}{agents})
		return
	}
	where := " AND j.agent_id=? AND j.project_id IS ?"
	args := []any{agent, nullIfEmpty(project)}
	if cursor != 0 {
		where += " AND j.rowid<?"
		args = append(args, cursor)
	}
	args = append(args, debugCommandJobLimit+1)
	jobs, err := querySlice(tx, `SELECT j.rowid,j.id,j.kind,
	CASE WHEN retired.staffing_archive_id IS NOT NULL OR EXISTS(SELECT 1 FROM snapshot_work_transfers p WHERE p.old_job_id=j.id)
	     THEN 'superseded' ELSE j.status END,COALESCE(t.title,''),timing.enqueued_at
	FROM jobs j LEFT JOIN tasks t ON t.id=j.task_id
	LEFT JOIN job_timing timing ON timing.job_id=j.id
	LEFT JOIN project_team_retired retired ON retired.kind='job' AND retired.id=j.id
	WHERE (retired.id IS NULL OR retired.staffing_archive_id IS NOT NULL)
	AND EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=j.id)`+where+" ORDER BY j.rowid DESC LIMIT ?", func(row *sql.Rows) (debugCommandJob, error) {
		var v debugCommandJob
		err := row.Scan(&v.Position, &v.ID, &v.Kind, &v.Status, &v.TaskTitle, &v.EnqueuedAt)
		return v, err
	}, args...)
	if err != nil {
		httpFailure(w, err)
		return
	}
	next := ""
	if len(jobs) > debugCommandJobLimit {
		jobs = jobs[:debugCommandJobLimit]
		next = strconv.FormatInt(jobs[len(jobs)-1].Position, 10)
	}
	if jobs == nil {
		jobs = []debugCommandJob{}
	}
	respond(w, http.StatusOK, struct {
		Jobs       []debugCommandJob `json:"jobs"`
		NextBefore string            `json:"next_before,omitempty"`
	}{jobs, next})
}
