package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// persistPreparedWorkRequest only adds a notice to work enqueued by this
// version. Older requests and retained-workspace leases are never rewritten.
func (s *Service) persistPreparedWorkRequest(j *job, rebound bool) error {
	return s.write(func(tx *sql.Tx) error {
		var oldPath, oldNotice string
		err := tx.QueryRow(`SELECT path,notice FROM fresh_workspace_notices WHERE job_id=?`, j.ID).Scan(&oldPath, &oldNotice)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			var reuse int
			if e := tx.QueryRow(`SELECT count(*) FROM workspace_reuse_leases WHERE job_id=?`, j.ID).Scan(&reuse); e != nil {
				return e
			}
			if reuse == 0 {
				var name, parent string
				e := tx.QueryRow(`SELECT a.name,COALESCE(i.parent_task_id,'') FROM jobs j JOIN project_workspace_jobs w ON w.job_id=j.id AND w.created=1 AND w.path=? JOIN agents a ON a.id=j.agent_id AND a.role='worker' AND a.project_id=j.project_id JOIN tasks t ON t.id=j.task_id AND t.project_id=j.project_id AND t.owner_id=j.agent_id AND t.status='queued' JOIN projects p ON p.id=j.project_id LEFT JOIN po_work_items i ON i.child_task_id=t.id LEFT JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=p.id WHERE j.id=? AND j.status='submitted' AND j.kind='work' AND j.agent_id=? AND j.project_id=? AND j.task_id=? AND (i.parent_task_id IS NULL OR parent.id IS NOT NULL)`, j.Request.Workspace, j.ID, j.Agent, j.Project, j.Task).Scan(&name, &parent)
				if e != nil {
					return fmt.Errorf("fresh workspace identity unavailable: %w", e)
				}
				if oldNotice == "" || oldPath != j.Request.Workspace {
					if oldNotice != "" && !rebound {
						return errors.New("fresh workspace notice path changed without no-start proof")
					}
					note := "\n\nApp-managed fresh workspace allocation: work job " + j.ID + ", project " + strconv.Quote(j.Project) + ", current task " + j.Task + ", registered worker " + strconv.Quote(name) + " with immutable agent ID " + j.Agent + ", and allocated path " + strconv.Quote(j.Request.Workspace) + "."
					if parent != "" {
						note += " Parent task " + parent + "."
					}
					note += " The service prepared this job's own allocation before launch; the agent ID and managed job establish its assignment, and the display name is informational. This is a fresh allocation, not a retained-workspace reuse reservation or permission to use another job's workspace. Check host process activity, mounts and free space separately when required. No legacy agent-chat-client or raw database lookup is needed to establish this allocation. Preserve stops, holds and uncertainty boundaries."
					if oldNotice != "" {
						if !strings.Contains(j.Request.Instructions, oldNotice) {
							return errors.New("fresh workspace notice is missing")
						}
						j.Request.Instructions = strings.Replace(j.Request.Instructions, oldNotice, note, 1)
					} else {
						j.Request.Instructions += note
					}
					if _, e = tx.Exec(`UPDATE fresh_workspace_notices SET path=?,notice=? WHERE job_id=?`, j.Request.Workspace, note, j.ID); e != nil {
						return e
					}
				}
			}
		}
		body, err := json.Marshal(j.Request)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND status='submitted'`, body, j.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("work request is no longer submitted")
		}
		return nil
	})
}
