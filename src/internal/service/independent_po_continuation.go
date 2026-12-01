package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"agentchat/src/internal/runtimeapi"
)

type independentContinuation struct{ parent, mode, assignment, receipt, work, input, note, hold, holdSource string }

func (s *Service) independentContinuationScope(tx *sql.Tx, j job) (out independentContinuation, ok bool, err error) {
	if j.Request.Role != "po" || j.Task == "" {
		return
	}
	var phase string
	switch j.Kind {
	case "po_followup":
		f, e := readPOFollowup(tx, j.Source)
		if e != nil {
			err = e
			return
		}
		if f.phase != "review" && f.phase != "accepted" {
			return
		}
		var restricted int
		err = tx.QueryRow(`SELECT (SELECT count(*) FROM po_child_receipt_corrections WHERE source_id=?)+(SELECT count(*) FROM po_child_receipt_recoveries WHERE source_id=?)`, j.Source, j.Source).Scan(&restricted)
		if err != nil || restricted != 0 {
			return
		}
		var n int
		err = tx.QueryRow(`SELECT count(*) FROM jobs WHERE id=? AND agent_id=? AND project_id=? AND task_id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, f.trigger, j.Agent, j.Project, j.Task).Scan(&n)
		if err != nil || n != 1 {
			return
		}
		out.mode = f.phase
		out.assignment = f.assignment
		out.receipt = f.review
		out.note = f.note
		phase = f.phase
	case "po_hold_investigation":
		var n int
		err = tx.QueryRow(`SELECT count(*),COALESCE(min(h.assignment_id),''),COALESCE(min(h.review_id),''),COALESCE(min(h.note_id),''),COALESCE(min(h.job_id),''),COALESCE(min(h.root_source_id),'') FROM local_hold_investigations i JOIN task_holds h ON h.job_id=i.hold_job_id AND h.status='active' WHERE i.source_id=? AND i.assessment_id IS NULL AND h.task_id=? AND h.project_id=? AND h.po_id=?`, j.Source, j.Task, j.Project, j.Agent).Scan(&n, &out.assignment, &out.receipt, &out.note, &out.hold, &out.holdSource)
		if err != nil || n != 1 {
			return
		}
		out.mode = "hold"
		phase = "blocked"
	default:
		return
	}
	var n int
	err = tx.QueryRow(`SELECT count(*),COALESCE(min(i.parent_task_id),''),COALESCE(min(w.id),''),COALESCE(min(w.source_id),'') FROM tasks c JOIN po_work_items i ON i.child_task_id=c.id JOIN tasks parent ON parent.id=i.parent_task_id AND parent.status='assigned' JOIN projects p ON p.id=c.project_id AND p.id=parent.project_id AND p.po_id=? AND p.stopped=0 JOIN direct_root_assignments d ON d.task_id=parent.id AND d.assignment_id=? JOIN messages receipt ON receipt.id=? AND receipt.task_id=c.id AND receipt.project_id=p.id AND receipt.recipient=p.po_id AND receipt.role='worker' JOIN agents worker ON worker.id=receipt.sender AND worker.role='worker' AND worker.project_id=p.id JOIN jobs w ON w.task_id=c.id AND w.agent_id=worker.id AND w.kind='work' AND w.status='completed' AND COALESCE(w.diagnostic,'')='' JOIN messages input ON input.id=w.source_id AND input.task_id=c.id AND input.seq<receipt.seq WHERE c.id=? AND c.status=? AND c.owner_id=p.po_id AND parent.owner_id=p.po_id AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id=parent.id) AND (?='hold' OR NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.status='active' AND h.task_id=c.id)) AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.status='pending' AND a.task_id IN (c.id,parent.id)) AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=c.id AND other.id<>? AND other.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id IN (p.po_id,worker.id)) OR (r.kind='task' AND r.id IN (c.id,parent.id)) OR (r.kind='job' AND r.id IN (w.id,?)))`, j.Agent, out.assignment, out.receipt, j.Task, phase, out.mode, j.ID, j.ID).Scan(&n, &out.parent, &out.work, &out.input)
	if err != nil || n != 1 {
		return
	}
	review := j
	review.Kind = "review"
	review.Source = out.receipt
	if _, e := activeReviewWorker(tx, review, j.Agent); errors.Is(e, errWorkflow) {
		return
	} else if e != nil {
		err = e
		return
	}
	scope := j
	scope.Task = out.parent
	current, e := projectPlanCurrent(tx, scope)
	if e != nil {
		err = e
		return
	}
	if !current {
		return
	}
	return out, true, nil
}

func (s *Service) continuationContextValid(tx *sql.Tx, j job, scope independentContinuation) (bool, error) {
	expected := map[string]bool{j.Source: false, scope.assignment: false, scope.receipt: false, scope.input: false}
	if scope.note != "" {
		expected[scope.note] = false
	}
	if scope.holdSource != "" {
		expected[scope.holdSource] = false
	}
	if len(j.Request.Context) != len(expected) {
		return false, nil
	}
	for _, m := range j.Request.Context {
		seen, exists := expected[m.ID]
		if !exists || seen {
			return false, nil
		}
		expected[m.ID] = true
		var sender, role, text string
		if err := tx.QueryRow(`SELECT sender,role,text FROM messages WHERE id=?`, m.ID).Scan(&sender, &role, &text); err != nil {
			return false, err
		}
		if m.Sender != sender || m.Role != role || m.Text != text {
			return false, nil
		}
		var n int
		if err := tx.QueryRow(`SELECT count(DISTINCT attachment_id) FROM message_attachments WHERE message_id=?`, m.ID).Scan(&n); err != nil {
			return false, err
		}
		if n != len(m.Attachments) {
			return false, nil
		}
		refs := map[string]bool{}
		for _, ref := range m.Attachments {
			if !continuationID.MatchString(ref.ID) || refs[ref.ID] || ref.SourcePath != "" || ref.Path != filepath.Join(s.dir, "attachments", ref.ID) {
				return false, nil
			}
			refs[ref.ID] = true
			if err := tx.QueryRow(`SELECT count(*) FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id WHERE l.message_id=? AND a.id=? AND a.name=? AND a.media_type=?`, m.ID, ref.ID, ref.Name, ref.MediaType).Scan(&n); err != nil {
				return false, err
			}
			if n < 1 {
				return false, nil
			}
		}
	}
	for _, seen := range expected {
		if !seen {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) validIndependentPOContinuation(tx *sql.Tx, j job) (bool, error) {
	var old, oldPath, project, po, parent, child, source, mode, assignment, receipt, work, input, note, hold, holdSource string
	err := tx.QueryRow(`SELECT uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,source_id,mode,assignment_id,receipt_id,work_job_id,work_source_id,note_id,hold_job_id,hold_source_id FROM independent_po_continuation_workspaces WHERE job_id=? AND blocked=0`, j.ID).Scan(&old, &oldPath, &project, &po, &parent, &child, &source, &mode, &assignment, &receipt, &work, &input, &note, &hold, &holdSource)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !j.Request.IndependentPOContinuationIsolation || j.Project != project || j.Agent != po || j.Task != child || j.Source != source || j.Request.ID != j.ID || j.Request.AgentID != po || j.Request.ProjectID != project || j.Request.TaskID != child || j.Request.Kind != j.Kind || j.Request.Role != "po" || j.Request.ReportOnly != (mode == "accepted") {
		return false, nil
	}
	var n int
	err = tx.QueryRow(`SELECT count(*) FROM jobs old JOIN persistent_workspace_jobs p ON p.job_id=old.id AND p.path=? JOIN clean_workspace_jobs c ON c.job_id=? AND c.path<>p.path WHERE old.id=? AND old.agent_id=? AND old.project_id=? AND old.task_id<>? AND c.project_id=? AND c.agent_id=?`, oldPath, j.ID, old, po, project, child, project, po).Scan(&n)
	if err != nil || n != 1 {
		return false, err
	}
	current, ok, err := s.independentContinuationScope(tx, j)
	if err != nil || !ok {
		return false, err
	}
	if current.parent != parent || current.mode != mode || current.assignment != assignment || current.receipt != receipt || current.work != work || current.input != input || current.note != note || current.hold != hold || current.holdSource != holdSource {
		return false, nil
	}
	return s.continuationContextValid(tx, j, current)
}

func (s *Service) rehomeIndependentPOContinuations(tx *sql.Tx, project string) error {
	rows, err := querySlice(tx, `SELECT j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),j.source_id,j.kind,j.status,j.request FROM jobs j JOIN persistent_workspace_jobs own ON own.job_id=j.id WHERE (?='' OR j.project_id=?) AND j.status='pending' AND j.kind IN ('po_followup','po_hold_investigation') AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM independent_po_continuation_workspaces x WHERE x.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM independent_review_workspaces x WHERE x.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM jobs running WHERE running.agent_id=j.agent_id AND running.status IN ('submitted','running')) ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		digest := sha256.Sum256([]byte(raw.ID))
		if _, e := os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		if err = raw.decodeRequest(); err != nil {
			continue
		}
		j := raw.job
		if j.Request.ID != j.ID || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project || j.Request.TaskID != j.Task || j.Request.Kind != j.Kind || j.Request.Role != "po" {
			continue
		}
		var old, path string
		var n int
		if err = tx.QueryRow(`SELECT count(*),COALESCE(min(old.id),''),COALESCE(min(prev.path),'') FROM persistent_workspace_jobs own JOIN persistent_workspace_jobs prev ON prev.project_id=own.project_id AND prev.agent_id=own.agent_id AND prev.path=own.path JOIN jobs old ON old.id=prev.job_id WHERE own.job_id=? AND old.status='uncertain' AND old.task_id<>?`, j.ID, j.Task).Scan(&n, &old, &path); err != nil {
			return err
		}
		if n != 1 {
			continue
		}
		scope, ok, e := s.independentContinuationScope(tx, j)
		if e != nil {
			return e
		}
		if !ok {
			continue
		}
		ids := map[string]bool{j.Source: true, scope.assignment: true, scope.receipt: true, scope.input: true}
		if scope.note != "" {
			ids[scope.note] = true
		}
		if scope.holdSource != "" {
			ids[scope.holdSource] = true
		}
		filtered := make([]runtimeapi.Message, 0, len(ids))
		for _, m := range j.Request.Context {
			if ids[m.ID] {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) != len(ids) {
			continue
		}
		j.Request.Context = filtered
		if ok, e = s.continuationContextValid(tx, j, scope); e != nil {
			return e
		} else if !ok {
			continue
		}
		var root string
		if e = tx.QueryRow(`SELECT path FROM persistent_project_workspaces WHERE project_id=?`, j.Project).Scan(&root); e != nil {
			return e
		}
		j.Request.Workspace = filepath.Join(root, "clean", j.ID)
		j.Request.Instructions = "Use only the pinned authorized task and receipt. Preserve stops, holds, approvals and uncertain effects. Do not dispatch, create staff or replay previous work."
		if scope.mode == "accepted" {
			j.Request.Instructions += " The worker receipt is already accepted; provide only the required report."
		} else if scope.mode == "hold" {
			j.Request.Instructions += " Assess only the existing hold and pinned evidence; return substantive private text, no actions or attachments."
		} else {
			j.Request.Instructions += " Review only the exact worker receipt and original assignment."
		}
		j.Request.IndependentPOContinuationIsolation = true
		j.Request.ReportOnly = scope.mode == "accepted"
		j.Request.ModelSelection = false
		j.Request.ReferenceSelection = false
		j.Request.CleanWorkspaceSelection = false
		j.Request.TechnicalHoldSelection = false
		j.Request.AllowTechnicalHoldResolution = false
		j.Request.InitialProjectPlan = false
		j.Request.ReplanPlanRows = nil
		j.Request.ArtifactRecovery = false
		j.Request.POCoordination = false
		payload, e := json.Marshal(j.Request)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO independent_po_continuation_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,source_id,mode,assignment_id,receipt_id,work_job_id,work_source_id,note_id,hold_job_id,hold_source_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, j.ID, old, path, j.Project, j.Agent, scope.parent, j.Task, j.Source, scope.mode, scope.assignment, scope.receipt, scope.work, scope.input, scope.note, scope.hold, scope.holdSource); e != nil {
			return e
		}
		if _, e = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, j.ID); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`, j.ID, j.Project, j.Agent, j.Request.Workspace, "pending:"+newID()); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND status='pending'`, payload, j.ID); e != nil {
			return e
		}
	}
	return nil
}
