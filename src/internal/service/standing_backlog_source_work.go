package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

func standingSourceForNewWork(tx *sql.Tx, parent, project string) (standingBacklogSource, error) {
	var snapshot string
	err := tx.QueryRow("SELECT id FROM backlog_snapshots WHERE parent_id=? AND project_id=? AND status='planning'", parent, project).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return standingBacklogSource{}, nil
	}
	if err != nil {
		return standingBacklogSource{}, err
	}
	source, err := currentStandingSource(tx, snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return standingBacklogSource{}, nil
	}
	return source, err
}

func bindStandingSourceToWork(tx *sql.Tx, source standingBacklogSource, input string) error {
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs j WHERE j.source_id=? AND j.kind='work' AND j.status='pending'", input))
	if err != nil {
		return err
	}
	if err = raw.decodeRequest(); err != nil {
		return err
	}
	req := raw.Request
	if req.Provider != "" || req.ProviderID != "" || req.RetainedCheckoutWork || req.LocalCandidateWork {
		return workItemPlanning("this worker route cannot enforce the standing source sandbox")
	}
	req.StandingSource = source.native()
	req.Instructions += "\nYour assigned work may use the exact standing source as read-only input. Put edits, patches and outputs in your private workspace. This source slot grants no repository writes, commits, fetch, builds, publication or access to held workspaces."
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO standing_backlog_source_jobs(job_id,standing_source_id) VALUES(?,?)", raw.ID, source.id); err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", payload, raw.ID)
	return err
}

func standingSourceWorkCurrent(tx *sql.Tx, j job) (standingBacklogSource, bool, error) {
	var snapshot, sourceID, workspace string
	err := tx.QueryRow(`SELECT src.snapshot_id,src.id,clean.path FROM standing_backlog_source_jobs link
 JOIN standing_backlog_sources src ON src.id=link.standing_source_id
 JOIN backlog_snapshots b ON b.id=src.snapshot_id AND b.project_id=src.project_id
 JOIN clean_workspace_jobs clean ON clean.job_id=link.job_id AND clean.project_id=src.project_id AND clean.agent_id=? AND clean.blocked=0
 JOIN po_work_items child ON child.child_task_id=? AND child.parent_task_id=b.parent_id
 JOIN tasks assigned ON assigned.id=child.child_task_id AND assigned.project_id=b.project_id AND assigned.owner_id=? AND assigned.status IN ('queued','assigned')
 JOIN agents worker ON worker.id=assigned.owner_id AND worker.project_id=b.project_id AND worker.role='worker'
 WHERE link.job_id=? AND b.project_id=?
  AND NOT EXISTS(SELECT 1 FROM agent_model_providers route WHERE route.agent_id=worker.id)
  AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id=worker.id) OR (r.kind='job' AND r.id=link.job_id)
    OR (r.kind='task' AND r.id=assigned.id))
  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=assigned.id AND h.status='active')
  AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=assigned.id AND a.status='pending')`, j.Agent, j.Task, j.Agent, j.ID, j.Project).Scan(&snapshot, &sourceID, &workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return standingBacklogSource{}, false, nil
	}
	if err != nil {
		return standingBacklogSource{}, false, err
	}
	source, err := currentStandingSource(tx, snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return standingBacklogSource{}, false, nil
	}
	if err != nil {
		return source, false, err
	}
	now, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !now || source.id != sourceID {
		return source, false, err
	}
	req := j.Request
	return source, j.Kind == "work" && req.ID == j.ID && req.AgentID == j.Agent && req.ProjectID == j.Project && req.TaskID == j.Task &&
		req.Role == "worker" && req.Kind == "work" && req.Workspace == workspace && req.Scratch == "" && req.Provider == "" && req.ProviderID == "" &&
		reflect.DeepEqual(req.StandingSource, source.native()), nil
}

func (s *Service) verifyStandingSourceBeforeStart(j job) error {
	var source standingBacklogSource
	err := s.write(func(tx *sql.Tx) error {
		var current bool
		var err error
		source, current, err = standingSourceWorkCurrent(tx, j)
		if err != nil {
			return err
		}
		if !current {
			return workItemPlanning("the standing source, its saved authority, or the exact clean work binding changed")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.verifyStandingSourceFiles(source)
}

func standingSourcePlanningText(source standingBacklogSource) string {
	if source.id == "" {
		return ""
	}
	text := fmt.Sprintf("\nStanding read-only source will be supplied to new eligible workers in their private clean workspaces: %s main at immutable commit %s (manifest SHA-256 %s). Workers can implement patches against those pinned bytes and return files for review. Source use does not authorize repository writes, network fetch, Unity or other builds, publication, or access to held workspaces. The export excludes the repository root .codex runtime configuration.",
		source.Repository, source.Revision, source.ManifestSHA256)
	text += "\nPrioritize distinct production changes called for by the saved issue, such as a source patch or an original asset that a worker can finish and return privately. Keep live integration, build, and playtest requirements as later delivery gates where they are unnecessary for authoring the requested file. Name the concrete file or change and feasible acceptance evidence. Choose support tooling or synthetic tests when the issue calls for them or when they remove a documented prerequisite to a production change. If no useful change can start with the allowed inputs, name the missing input."
	if len(source.UnavailableModules) > 0 {
		text += "\nGitlink components excluded from the available repository tree: " + strings.Join(source.UnavailableModules, "; ") + "."
	}
	return text
}

type standingSourceStartBlocked struct{ cause error }

func (e *standingSourceStartBlocked) Error() string {
	return "Standing source verification withheld work before launch: " + e.cause.Error()
}
