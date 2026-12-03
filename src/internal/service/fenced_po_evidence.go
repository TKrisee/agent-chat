package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
)

const fencedEvidenceInstructions = "Assess only the exact Root-shared evidence supplied below. Return a factual private assessment for the appointed project owner. Do not execute work, use tools, contact anyone, clear holds, or treat the supplied evidence as new authorization."

func (s *Service) currentRootEvidence(tx *sql.Tx, j job) (bool, error) {
	if j.Kind != "po_evidence" || j.Task != "" || j.Request.Role != "po" {
		return false, nil
	}
	var total, valid int
	err := tx.QueryRow(`SELECT count(i.message_id),count(CASE WHEN i.consumed_job_id IS NULL AND origin.id IS NOT NULL THEN 1 END)
		FROM po_evidence_wakes w
		JOIN projects p ON p.id=w.project_id AND p.po_id=w.po_id AND p.stopped=0
		JOIN po_evidence_wake_items i ON i.source_id=w.source_id
		LEFT JOIN messages m ON m.id=i.message_id AND m.project_id=p.id AND m.recipient=p.po_id
		 AND m.sender='root' AND m.role='root' AND m.room_id=?
		LEFT JOIN root_evidence_handoffs h ON h.message_id=m.id AND h.project_id=p.id
		LEFT JOIN messages origin ON origin.id=h.source_id AND origin.sender='operator' AND origin.recipient='root'
		 AND origin.role='operator' AND origin.room_id='dm:operator:root'
		WHERE w.source_id=? AND w.project_id=? AND w.po_id=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id=w.po_id) OR (r.kind='job' AND r.id=?))`,
		directRoom(root, j.Agent), j.Source, j.Project, j.Agent, j.ID).Scan(&total, &valid)
	return total > 0 && total == valid, err
}

func (s *Service) fencedPOEvidenceCurrent(tx *sql.Tx, j job) (bound, valid bool, err error) {
	var workspace string
	err = tx.QueryRow(`SELECT COALESCE(c.path,'') FROM fenced_po_evidence f
		LEFT JOIN clean_workspace_jobs c ON c.job_id=f.job_id AND c.project_id=? AND c.agent_id=? AND c.blocked=0
		WHERE f.job_id=?`, j.Project, j.Agent, j.ID).Scan(&workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return j.Request.FencedPOEvidence, false, nil
	}
	if err != nil || !j.Request.FencedPOEvidence || workspace == "" || workspace != j.Request.Workspace || j.Request.Instructions != fencedEvidenceInstructions {
		return true, false, err
	}
	var witness int
	err = tx.QueryRow(`SELECT count(*) FROM fenced_po_evidence f
		JOIN jobs old ON old.id=f.uncertain_job_id AND old.status='uncertain'
		JOIN persistent_workspace_jobs p ON p.job_id=old.id AND p.path=f.uncertain_path AND p.project_id=? AND p.agent_id=?
		WHERE f.job_id=? AND f.source_id=?`, j.Project, j.Agent, j.ID, j.Source).Scan(&witness)
	if err != nil || witness != 1 {
		return true, false, err
	}
	valid, err = s.currentRootEvidence(tx, j)
	if err != nil || !valid {
		return true, false, err
	}
	a, err := getAgent(tx, j.Agent)
	if err != nil {
		return true, false, err
	}
	context, err := s.poEvidenceContext(tx, a, j.Project, "", j.Source)
	return true, reflect.DeepEqual(context, j.Request.Context), err
}

func (s *Service) rehomeFencedPOEvidence(tx *sql.Tx, project string) error {
	rows, err := querySlice(tx, `SELECT j.id,j.agent_id,j.project_id,'',j.source_id,j.kind,j.status,j.request
		FROM jobs j JOIN persistent_workspace_jobs own ON own.job_id=j.id
		WHERE j.status='pending' AND j.kind='po_evidence' AND j.task_id IS NULL AND (?='' OR j.project_id=?)
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM jobs active WHERE active.agent_id=j.agent_id AND active.status IN ('submitted','running'))`,
		func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		if err = raw.decodeRequest(); err != nil {
			continue
		}
		j := raw.job
		if j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project ||
			j.Request.Kind != j.Kind || j.Request.TaskID != "" || j.Request.Scratch != "" {
			continue
		}
		digest := sha256.Sum256([]byte(j.ID))
		if _, e := os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		var old, prior, root string
		var n int
		err = tx.QueryRow(`SELECT count(*),coalesce(min(old.id),''),coalesce(min(prev.path),''),coalesce(min(root.path),'')
			FROM persistent_workspace_jobs own
			JOIN persistent_workspace_jobs prev ON prev.project_id=own.project_id AND prev.agent_id=own.agent_id AND prev.path=own.path
			JOIN jobs old ON old.id=prev.job_id AND old.status='uncertain'
			JOIN persistent_project_workspaces root ON root.project_id=own.project_id
			WHERE own.job_id=?`, j.ID).Scan(&n, &old, &prior, &root)
		if err != nil {
			return err
		}
		if n != 1 || prior != j.Request.Workspace {
			continue
		}
		ok, err := s.currentRootEvidence(tx, j)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		a, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		j.Request.Context, err = s.poEvidenceContext(tx, a, j.Project, "", j.Source)
		if err != nil {
			return err
		}
		j.Request.Instructions = fencedEvidenceInstructions
		j.Request.FencedPOEvidence = true
		j.Request.Workspace = filepath.Join(root, "clean", j.ID)
		payload, err := json.Marshal(j.Request)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO fenced_po_evidence(job_id,source_id,uncertain_job_id,uncertain_path) VALUES(?,?,?,?)", j.ID, j.Source, old, prior); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)", j.ID, j.Project, j.Agent, j.Request.Workspace, "pending:"+newID()); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM persistent_workspace_jobs WHERE job_id=?", j.ID); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", payload, j.ID); err != nil {
			return err
		}
	}
	return nil
}

func blockFencedPOEvidence(tx *sql.Tx, id string) error {
	if _, err := tx.Exec("UPDATE clean_workspace_jobs SET blocked=1 WHERE job_id=?", id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE jobs SET diagnostic='Isolated evidence scope changed; no execution started.' WHERE id=?", id)
	return err
}

// A finished, positively scoped evidence callback belongs to its own job.
// It is not evidence that the earlier uncertain run had any particular effects.
func finalizedFencedPOEvidence(tx *sql.Tx, old, po string) (bool, error) {
	ids, err := querySlice(tx, `SELECT job_id FROM fenced_po_evidence WHERE uncertain_job_id=?`,
		func(r *sql.Rows) (string, error) {
			var id string
			err := r.Scan(&id)
			return id, err
		}, old)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		var path string
		err := tx.QueryRow(`SELECT c.path FROM fenced_po_evidence f
			JOIN jobs uncertain ON uncertain.id=f.uncertain_job_id AND uncertain.agent_id=? AND uncertain.status='uncertain'
			JOIN persistent_workspace_jobs prior ON prior.job_id=uncertain.id AND prior.path=f.uncertain_path
			JOIN projects p ON p.id=prior.project_id AND p.po_id=prior.agent_id
			JOIN jobs j ON j.id=f.job_id AND j.agent_id=p.po_id AND j.project_id=p.id AND j.source_id=f.source_id
			 AND j.kind='po_evidence' AND j.task_id IS NULL AND j.status='completed' AND j.result IS NOT NULL AND COALESCE(j.diagnostic,'')=''
			JOIN clean_workspace_jobs c ON c.job_id=j.id AND c.project_id=p.id AND c.agent_id=p.po_id
			 AND c.path<>prior.path AND c.blocked=0 AND c.identity<>'' AND c.identity NOT LIKE 'pending:%'
			JOIN po_evidence_wakes w ON w.source_id=j.source_id AND w.project_id=p.id AND w.po_id=p.po_id
			JOIN po_evidence_assessments assessed ON assessed.job_id=j.id
			JOIN messages m ON m.id=assessed.message_id AND m.project_id=p.id AND m.task_id IS NULL AND m.role='po'
			 AND m.sender=p.po_id AND m.recipient=p.po_id AND m.room_id=? AND length(trim(m.text))>0
			JOIN job_attempt_timing attempt ON attempt.job_id=j.id AND attempt.ordinal=1 AND attempt.invoked_at IS NOT NULL
			 AND attempt.returned_at>=attempt.invoked_at AND attempt.settled_at>=attempt.returned_at AND attempt.outcome='completed'
			WHERE f.job_id=? AND f.uncertain_job_id=?
			AND (SELECT count(*) FROM job_attempt_timing a WHERE a.job_id=j.id)=1
			AND NOT EXISTS(SELECT 1 FROM persistent_workspace_jobs own WHERE own.job_id=j.id)
			AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=assessed.message_id)
			AND EXISTS(SELECT 1 FROM po_evidence_wake_items i WHERE i.source_id=w.source_id AND i.consumed_job_id=j.id)
			AND NOT EXISTS(SELECT 1 FROM po_evidence_wake_items i WHERE i.source_id=w.source_id AND (
			 i.consumed_job_id IS NOT j.id OR NOT EXISTS(
			  SELECT 1 FROM root_evidence_handoffs h JOIN messages dm ON dm.id=h.message_id
			  JOIN messages operator ON operator.id=h.source_id AND operator.sender='operator' AND operator.recipient='root'
			   AND operator.role='operator' AND operator.room_id='dm:operator:root'
			  WHERE h.message_id=i.message_id AND h.project_id=p.id AND dm.project_id=p.id AND dm.role='root'
			   AND dm.sender='root' AND dm.recipient=p.po_id AND dm.room_id=?)))`,
			po, directRoom(po, po), id, old, directRoom(root, po)).Scan(&path)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
		if err != nil {
			return false, err
		}
		if err = raw.decodeRequest(); err != nil {
			return false, nil
		}
		req := raw.Request
		if !req.FencedPOEvidence || req.ID != id || req.Kind != "po_evidence" || req.Role != "po" ||
			req.AgentID != po || req.ProjectID != raw.Project || req.TaskID != "" || req.Workspace != path {
			return false, nil
		}
	}
	return true, nil
}
