package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type workspaceProofQuery interface{ QueryRow(string, ...any) *sql.Row }

// workspaceLineage verifies each durable reuse binding back to its original
// app-created directory. Every link retains the same owner, parent and inode.
func workspaceLineage(q workspaceProofQuery, source, project, worker, parent, root, path, identity string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Dir(path) != root {
		return fmt.Errorf("invalid allocation root")
	}
	seen := map[string]bool{}
	for source != "" {
		if seen[source] || len(seen) >= 256 {
			return fmt.Errorf("cyclic or excessive workspace lineage")
		}
		seen[source] = true
		var registered string
		var previous, leasePath, leaseIdentity sql.NullString
		err := q.QueryRow(`SELECT w.path,l.source_job_id,l.path,l.identity FROM jobs j JOIN project_workspace_jobs w ON w.job_id=j.id AND w.created=1 JOIN po_work_items i ON i.child_task_id=j.task_id AND i.parent_task_id=? LEFT JOIN workspace_reuse_leases l ON l.job_id=j.id WHERE j.id=? AND j.project_id=? AND j.agent_id=? AND j.kind='work' AND j.status='completed' AND COALESCE(j.diagnostic,'')=''`, parent, source, project, worker).Scan(&registered, &previous, &leasePath, &leaseIdentity)
		if err != nil || registered != path {
			return fmt.Errorf("workspace lineage binding unavailable")
		}
		if !previous.Valid {
			if path != filepath.Join(root, source) {
				return fmt.Errorf("workspace origin mismatch")
			}
			return nil
		}
		if previous.String == "" || !leasePath.Valid || leasePath.String != path || !leaseIdentity.Valid || leaseIdentity.String != identity {
			return fmt.Errorf("workspace lineage lease mismatch")
		}
		source = previous.String
	}
	return fmt.Errorf("workspace lineage incomplete")
}

// Legacy worker receipts have no direct job foreign key. A single work
// attempt and a single later reviewed receipt are required to avoid guessing.
func workspaceSourceProven(q workspaceProofQuery, source string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM jobs old JOIN tasks c ON c.id=old.task_id AND c.status='completed' JOIN projects p ON p.id=old.project_id JOIN messages input ON input.id=old.source_id AND input.task_id=c.id AND input.project_id=p.id WHERE old.id=? AND old.kind='work' AND old.status='completed' AND COALESCE(old.diagnostic,'')='' AND (SELECT count(*) FROM jobs x WHERE x.task_id=c.id AND x.kind='work')=1 AND (SELECT count(*) FROM messages m WHERE m.task_id=c.id AND m.project_id=p.id AND m.sender=old.agent_id AND m.recipient=p.po_id AND m.role='worker')=1 AND EXISTS(SELECT 1 FROM messages m WHERE m.task_id=c.id AND m.project_id=p.id AND m.sender=old.agent_id AND m.recipient=p.po_id AND m.role='worker' AND m.seq>input.seq AND (
		EXISTS(SELECT 1 FROM jobs review WHERE review.source_id=m.id AND review.task_id=c.id AND review.project_id=p.id AND review.agent_id=p.po_id AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')='' AND review.rowid>old.rowid)
		OR EXISTS(SELECT 1 FROM po_followups f JOIN jobs corrected ON corrected.source_id=f.source_id AND corrected.kind='po_followup' AND corrected.task_id=c.id AND corrected.project_id=p.id AND corrected.agent_id=p.po_id AND corrected.status='completed' AND COALESCE(corrected.diagnostic,'')='' AND corrected.result IS NOT NULL JOIN jobs failed ON failed.id=f.trigger_id AND failed.kind='review' AND failed.source_id=m.id AND failed.task_id=c.id AND failed.project_id=p.id AND failed.agent_id=p.po_id AND failed.status='completed' AND COALESCE(failed.diagnostic,'')<>'' AND failed.rowid>old.rowid AND corrected.rowid>failed.rowid JOIN po_work_items child ON child.child_task_id=c.id WHERE f.review_id=m.id AND f.phase='review' AND EXISTS(
			SELECT 1 FROM po_child_receipt_corrections r WHERE r.source_id=f.source_id AND r.task_id=c.id AND r.review_job_id=failed.id AND r.parent_task_id=child.parent_task_id
			UNION ALL SELECT 1 FROM po_child_receipt_recoveries r WHERE r.source_id=f.source_id AND r.task_id=c.id AND r.review_job_id=failed.id AND r.parent_task_id=child.parent_task_id
			UNION ALL SELECT 1 FROM po_child_receipt_corrections retry
			JOIN jobs first ON first.id=retry.review_job_id AND first.task_id=c.id AND first.project_id=p.id AND first.agent_id=p.po_id
				AND first.kind='po_followup' AND first.status='completed' AND first.diagnostic=? AND first.rowid>failed.rowid AND first.rowid<corrected.rowid
			JOIN po_followups prior ON prior.source_id=first.source_id AND prior.trigger_id=failed.id AND prior.ordinal=1 AND prior.phase=f.phase
				AND prior.review_id=f.review_id AND prior.assignment_id=f.assignment_id AND prior.note_id IS f.note_id
			JOIN po_child_receipt_corrections r ON r.source_id=prior.source_id AND r.task_id=c.id AND r.review_job_id=failed.id AND r.parent_task_id=child.parent_task_id
			WHERE f.ordinal=2 AND retry.source_id=f.source_id AND retry.task_id=c.id AND retry.parent_task_id=child.parent_task_id AND failed.diagnostic=?
		))
	))`, source, incompleteReceiptDiagnostic, (&childPlanningConflictError{}).Error()).Scan(&n)
	return n == 1, err
}

// reserveWorkspaceReuse adopts the currently observed identity of the exact
// previously app-created allocation. This does not assert its historical inode.
func (s *Service) reserveWorkspaceReuse(tx *sql.Tx, parent job, po, worker, childSource, sourceJob string) error {
	proven, err := workspaceSourceProven(tx, sourceJob)
	if err != nil {
		return err
	}
	if !proven {
		return workItemPlanning("prior workspace work and receipt provenance is ambiguous")
	}
	var path, root string
	err = tx.QueryRow(`SELECT w.path,r.path FROM jobs old JOIN project_workspace_jobs w ON w.job_id=old.id AND w.created=1 JOIN project_workspace_roots r ON r.project_id=old.project_id JOIN tasks c ON c.id=old.task_id AND c.status='completed' JOIN po_work_items i ON i.child_task_id=c.id AND i.parent_task_id=? JOIN projects p ON p.id=old.project_id AND p.po_id=? AND p.stopped=0 JOIN agents a ON a.id=old.agent_id AND a.id=? AND a.role='worker' AND a.project_id=p.id WHERE p.id=? AND old.id=? AND old.kind='work' AND old.status='completed' AND COALESCE(old.diagnostic,'')='' AND old.project_id=p.id AND old.id=(SELECT id FROM jobs WHERE task_id=c.id AND kind='work' ORDER BY rowid DESC LIMIT 1) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (c.id,i.parent_task_id) AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id IN (c.id,i.parent_task_id) AND ap.status='pending') AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases l JOIN jobs x ON x.id=l.job_id WHERE l.source_job_id=old.id AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.agent_id=old.agent_id AND x.source_id<>? AND x.kind='work' AND x.status IN ('pending','submitted','running','uncertain'))`, parent.Task, po, worker, parent.Project, sourceJob, childSource).Scan(&path, &root)
	if errors.Is(err, sql.ErrNoRows) {
		return workItemPlanning("prior workspace is unavailable or not eligible for reuse")
	}
	if err != nil {
		return err
	}
	var conflicts int
	if err = tx.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND id<>? AND status IN ('pending','submitted','running','uncertain')`, parent.Task, parent.ID).Scan(&conflicts); err != nil {
		return err
	}
	if conflicts != 0 {
		return workItemPlanning("parent has unsettled work; workspace reuse withheld")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != filepath.Clean(root) {
		return workItemPlanning("workspace root is unavailable or changed")
	}
	identity, err := workspaceIdentity(path)
	if err != nil {
		return workItemPlanning("prior workspace identity unavailable: " + err.Error())
	}
	if err = workspaceLineage(tx, sourceJob, parent.Project, worker, parent.Task, root, path, identity); err != nil {
		return workItemPlanning("prior workspace registry is invalid")
	}
	var id string
	var raw []byte
	if err = tx.QueryRow(`SELECT id,request FROM jobs WHERE agent_id=? AND source_id=? AND kind='work' AND status='pending'`, worker, childSource).Scan(&id, &raw); err != nil {
		return err
	}
	var req runtimeapi.Request
	if err = json.Unmarshal(raw, &req); err != nil {
		return err
	}
	old := req.Workspace
	req.Workspace = path
	req.Instructions = strings.Replace(req.Instructions, "Operator-authorized fresh job workspace: "+old+".", "Operator-authorized retained workspace: "+path+". This allocation is exclusively leased to this job; preserve its existing files and evidence.", 1)
	assigned, err := getAgent(tx, worker)
	if err != nil {
		return err
	}
	req.Instructions += "\n\nApp-managed workspace reservation: current work job " + id + " is leased the registered allocation " + strconv.Quote(path) + " from accepted prior work job " + sourceJob + " under the same project and parent. The registered worker is " + strconv.Quote(assigned.Name) + " with immutable agent ID " + assigned.ID + ". The agent ID and service-verified lease establish the managed identity; the display name is informational. The service checks the allocation identity and lease before launch. This reservation does not establish current host process activity, mount state or free space; check those separately when the assigned work requires them. No legacy agent-chat-client or raw database lookup is needed to establish this reservation. Preserve existing evidence and all stop, hold and uncertainty boundaries."
	req.Instructions += " Reservation identifiers: project " + strconv.Quote(parent.Project) + ", current task " + req.TaskID + ", parent task " + parent.Task + "."
	raw, err = json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO workspace_reuse_leases(job_id,source_job_id,path,identity) VALUES(?,?,?,?)`, id, sourceJob, path, identity); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE project_workspace_jobs SET path=?,created=1 WHERE job_id=?`, path, id); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, raw, id)
	return err
}

func (s *Service) validateWorkspaceReuse(id, path string) (bool, error) {
	return s.validateWorkspaceReuseMode(id, path, false)
}

func (s *Service) validateWorkspaceReuseMode(id, path string, receive bool) (bool, error) {
	var expected, identity string
	err := s.db.QueryRow(`SELECT path,identity FROM workspace_reuse_leases WHERE job_id=?`, id).Scan(&expected, &identity)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if expected != path {
		return true, fmt.Errorf("retained workspace binding changed")
	}
	var source string
	if err = s.db.QueryRow(`SELECT source_job_id FROM workspace_reuse_leases WHERE job_id=?`, id).Scan(&source); err != nil {
		return true, err
	}
	proven, err := workspaceSourceProven(s.db, source)
	if err != nil {
		return true, err
	}
	if !proven {
		return true, fmt.Errorf("retained workspace source provenance is ambiguous")
	}
	var valid int
	err = s.db.QueryRow(`SELECT count(*) FROM workspace_reuse_leases l JOIN jobs j ON j.id=l.job_id JOIN jobs old ON old.id=l.source_job_id AND old.status='completed' AND old.kind='work' AND old.agent_id=j.agent_id AND old.project_id=j.project_id JOIN project_workspace_jobs w ON w.job_id=old.id AND w.created=1 AND w.path=l.path JOIN po_work_items source ON source.child_task_id=old.task_id JOIN po_work_items target ON target.child_task_id=j.task_id AND target.parent_task_id=source.parent_task_id JOIN projects p ON p.id=j.project_id AND p.stopped=0 JOIN tasks parent ON parent.id=source.parent_task_id AND parent.owner_id=p.po_id AND parent.status='assigned' WHERE l.job_id=? AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.agent_id=j.agent_id AND x.id<>j.id AND x.kind='work' AND (x.status IN ('submitted','running','uncertain') OR (x.status='pending' AND (NOT ? OR x.rowid<j.rowid)))) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (source.parent_task_id,old.task_id,j.task_id) AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE (a.task_id IN (old.task_id,j.task_id) OR (a.task_id=source.parent_task_id AND NOT ?)) AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases other JOIN jobs x ON x.id=other.job_id WHERE other.source_job_id=l.source_job_id AND other.job_id<>l.job_id AND x.status IN ('pending','submitted','running','uncertain'))`, id, receive, receive).Scan(&valid)
	if err != nil {
		return true, err
	}
	if valid != 1 {
		return true, fmt.Errorf("retained workspace lease is no longer eligible")
	}
	err = s.db.QueryRow(`SELECT count(*) FROM workspace_reuse_leases l JOIN jobs old ON old.id=l.source_job_id AND COALESCE(old.diagnostic,'')='' JOIN tasks c ON c.id=old.task_id AND c.status='completed' JOIN projects p ON p.id=old.project_id JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po' JOIN project_workspace_roots r ON r.project_id=p.id WHERE l.job_id=? AND r.path=? AND old.id=(SELECT id FROM jobs WHERE task_id=c.id AND kind='work' ORDER BY rowid DESC LIMIT 1) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.status IN ('pending','submitted','running','uncertain'))`, id, filepath.Dir(path)).Scan(&valid)
	if err != nil {
		return true, err
	}
	if valid != 1 {
		return true, fmt.Errorf("retained workspace source no longer eligible")
	}
	root := filepath.Dir(path)
	var project, worker, parent string
	if err = s.db.QueryRow(`SELECT j.project_id,j.agent_id,i.parent_task_id FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE j.id=?`, id).Scan(&project, &worker, &parent); err != nil {
		return true, err
	}
	if err = workspaceLineage(s.db, source, project, worker, parent, root, path, identity); err != nil {
		return true, fmt.Errorf("retained workspace lineage changed: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return true, fmt.Errorf("retained workspace root changed")
	}
	actual, err := workspaceIdentity(path)
	if err != nil || actual != identity {
		return true, fmt.Errorf("retained workspace identity changed")
	}
	_, err = os.Stat(path)
	return true, err
}
