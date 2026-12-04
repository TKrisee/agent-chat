package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// bindCleanWorkspace switches only the just-enqueued work item, before any
// process can observe it. Its durable reservation is still app-owned.
func (s *Service) bindCleanWorkspace(tx *sql.Tx, project, agentID, source string) error {
	var id string
	if err := tx.QueryRow(`SELECT id FROM jobs WHERE project_id=? AND agent_id=? AND source_id=? AND kind='work' AND status='pending'`, project, agentID, source).Scan(&id); err != nil {
		return err
	}
	var external int
	if err := tx.QueryRow(`SELECT (SELECT count(*) FROM project_workspace_roots WHERE project_id=?)+(SELECT count(*) FROM project_workspace_jobs WHERE job_id=?)`, project, id).Scan(&external); err != nil {
		return err
	}
	if external != 0 {
		return workItemPlanning("clean workspace is unavailable after the project workspace configuration changed")
	}
	var root string
	if err := tx.QueryRow(`SELECT path FROM persistent_project_workspaces WHERE project_id=?`, project).Scan(&root); err != nil {
		return errors.New("clean workspace requires app-owned project reservation")
	}
	path := filepath.Join(root, "clean", id)
	if _, err := tx.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, id); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`, id, project, agentID, path, "pending:"+newID())
	return err
}

func (s *Service) prepareCleanWorkspace(j job) (string, bool, error) {
	var project, agentID, path, identity, root, rootID string
	err := s.db.QueryRow(`SELECT c.project_id,c.agent_id,c.path,c.identity,p.path,p.identity FROM clean_workspace_jobs c JOIN persistent_project_workspaces p ON p.project_id=c.project_id WHERE c.job_id=?`, j.ID).Scan(&project, &agentID, &path, &identity, &root, &rootID)
	if errors.Is(err, sql.ErrNoRows) {
		if s.isNewWorkspacePath(j, "clean", j.ID) {
			return "", true, errors.New("clean workspace binding missing")
		}
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return "", true, err
	}
	allowedKind := j.Kind == "work"
	if j.Request.FencedPODirectReceipt && j.Kind == runtimeapi.FencedPODirectReceiptKind {
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM fenced_po_direct_receipts WHERE job_id=? AND source_id=?)`,
			j.ID, j.Source).Scan(&allowedKind); err != nil {
			return "", true, err
		}
	}

	if j.Request.FencedPOEvidence && j.Kind == "po_evidence" {
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM fenced_po_evidence WHERE job_id=? AND source_id=?)`,
			j.ID, j.Source).Scan(&allowedKind); err != nil {
			return "", true, err
		}
	}

	if !allowedKind && j.Request.IndependentReviewIsolation && (j.Kind == "review" || j.Kind == "po_followup") {
		var marker int
		if err = s.db.QueryRow(`SELECT count(*) FROM independent_review_workspaces WHERE job_id=? AND project_id=? AND po_id=? AND blocked=0`, j.ID, project, agentID).Scan(&marker); err != nil {
			return "", true, err
		}
		allowedKind = marker == 1
	}
	if !allowedKind && j.Request.IndependentPOContinuationIsolation && (j.Kind == "po_followup" || j.Kind == "po_hold_investigation") {
		var marker int
		if err = s.db.QueryRow(`SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=? AND project_id=? AND po_id=? AND blocked=0`, j.ID, project, agentID).Scan(&marker); err != nil {
			return "", true, err
		}
		allowedKind = marker == 1
	}
	if !allowedKind && j.Request.IndependentParentOutcome && j.Kind == "po_followup" {
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_wakes w JOIN jobs j ON j.source_id=w.source_id AND j.task_id=w.parent_task_id
			WHERE j.id=? AND j.project_id=? AND j.agent_id=? AND w.source_id=?)`, j.ID, project, agentID, j.Source).Scan(&allowedKind); err != nil {
			return "", true, err
		}
	}
	if !allowedKind && j.Request.IsolatedDirectAssignment && j.Kind == "assignment" {
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments WHERE job_id=? AND project_id=? AND po_id=? AND source_id=? AND blocked=0)`, j.ID, project, agentID, j.Source).Scan(&allowedKind); err != nil {
			return "", true, err
		}
	}
	if !allowedKind || j.Project != project || j.Agent != agentID || root != filepath.Join(base, project) || path != filepath.Join(root, "clean", j.ID) {
		return "", true, errors.New("clean workspace binding changed")
	}
	actual, err := persistentReservedDirectory(root, rootID)
	if err != nil {
		return "", true, err
	}
	if strings.HasPrefix(rootID, "pending:") {
		if _, err = s.db.Exec(`UPDATE persistent_project_workspaces SET identity=? WHERE project_id=? AND identity=?`, actual, project, rootID); err != nil {
			return "", true, err
		}
	}
	for _, dir := range []string{filepath.Join(root, "shared"), filepath.Join(root, "workspaces"), filepath.Join(root, "clean")} {
		if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", true, err
		}
		if _, err = persistentDirectoryIdentity(dir); err != nil {
			return "", true, err
		}
	}
	actual, err = persistentReservedDirectory(path, identity)
	if err != nil {
		return "", true, err
	}
	if strings.HasPrefix(identity, "pending:") {
		if _, err = s.db.Exec(`UPDATE clean_workspace_jobs SET identity=? WHERE job_id=? AND identity=?`, actual, j.ID, identity); err != nil {
			return "", true, err
		}
	}
	return path, true, nil
}

func (s *Service) verifyCleanWorkspace(tx *sql.Tx, j job) (bool, error) {
	var project, agentID, path, identity, root, rootID string
	err := tx.QueryRow(`SELECT c.project_id,c.agent_id,c.path,c.identity,p.path,p.identity FROM clean_workspace_jobs c JOIN persistent_project_workspaces p ON p.project_id=c.project_id WHERE c.job_id=?`, j.ID).Scan(&project, &agentID, &path, &identity, &root, &rootID)
	if errors.Is(err, sql.ErrNoRows) {
		if s.isNewWorkspacePath(j, "clean", j.ID) {
			return true, errors.New("clean workspace binding missing")
		}
		return false, nil
	}
	if err != nil {
		return true, err
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return true, err
	}
	allowedKind := j.Kind == "work"
	if j.Request.FencedPODirectReceipt && j.Kind == runtimeapi.FencedPODirectReceiptKind {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM fenced_po_direct_receipts WHERE job_id=? AND source_id=?)`,
			j.ID, j.Source).Scan(&allowedKind); err != nil {
			return true, err
		}
	}

	if j.Request.FencedPOEvidence && j.Kind == "po_evidence" {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM fenced_po_evidence WHERE job_id=? AND source_id=?)`,
			j.ID, j.Source).Scan(&allowedKind); err != nil {
			return true, err
		}
	}

	if !allowedKind && j.Request.IndependentReviewIsolation && (j.Kind == "review" || j.Kind == "po_followup") {
		var marker int
		if err = tx.QueryRow(`SELECT count(*) FROM independent_review_workspaces WHERE job_id=? AND project_id=? AND po_id=? AND blocked=0`, j.ID, project, agentID).Scan(&marker); err != nil {
			return true, err
		}
		allowedKind = marker == 1
	}
	if !allowedKind && j.Request.IndependentPOContinuationIsolation && (j.Kind == "po_followup" || j.Kind == "po_hold_investigation") {
		var marker int
		if err = tx.QueryRow(`SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=? AND project_id=? AND po_id=? AND blocked=0`, j.ID, project, agentID).Scan(&marker); err != nil {
			return true, err
		}
		allowedKind = marker == 1
	}
	if !allowedKind && j.Request.IndependentParentOutcome && j.Kind == "po_followup" {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_independent_outcome_wakes w JOIN jobs j ON j.source_id=w.source_id AND j.task_id=w.parent_task_id
			WHERE j.id=? AND j.project_id=? AND j.agent_id=? AND w.source_id=?)`, j.ID, project, agentID, j.Source).Scan(&allowedKind); err != nil {
			return true, err
		}
	}
	if !allowedKind && j.Request.IsolatedDirectAssignment && j.Kind == "assignment" {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments WHERE job_id=? AND project_id=? AND po_id=? AND source_id=? AND blocked=0)`, j.ID, project, agentID, j.Source).Scan(&allowedKind); err != nil {
			return true, err
		}
	}
	if !allowedKind || j.Project != project || j.Agent != agentID || j.Request.Workspace != path || root != filepath.Join(base, project) || path != filepath.Join(root, "clean", j.ID) {
		return true, errors.New("clean workspace binding changed")
	}
	for _, p := range []string{root, filepath.Join(root, "clean"), path} {
		if _, err = persistentDirectoryIdentity(p); err != nil {
			return true, err
		}
	}
	actual, err := persistentDirectoryIdentity(root)
	if err != nil || actual != rootID {
		return true, errors.New("clean project workspace identity changed")
	}
	actual, err = persistentDirectoryIdentity(path)
	if err != nil || actual != identity {
		return true, errors.New("clean workspace identity changed")
	}
	return true, nil
}
