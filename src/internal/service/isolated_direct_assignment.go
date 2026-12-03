package service

import (
	"agentchat/src/internal/runtimeapi"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// A fresh direct assignment may use a separate workspace without changing the
// custody or status of any earlier uncertain turn.
func (s *Service) rehomeIsolatedDirectAssignments(tx *sql.Tx, project string) error {
	rows, err := querySlice(tx, `SELECT j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),j.source_id,j.kind,j.status,j.request FROM jobs j JOIN persistent_workspace_jobs own ON own.job_id=j.id JOIN direct_root_assignments d ON d.task_id=j.task_id AND d.assignment_id=j.source_id WHERE (?='' OR j.project_id=?) AND NOT EXISTS(SELECT 1 FROM po_decision_assignments x WHERE x.task_id=j.task_id) AND j.kind='assignment' AND j.status='pending' AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM isolated_direct_assignments x WHERE x.job_id=j.id) AND NOT EXISTS(SELECT 1 FROM jobs live WHERE live.agent_id=j.agent_id AND live.status IN ('submitted','running'))`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		digest := sha256.Sum256([]byte(raw.ID))
		if _, e := os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		if raw.decodeRequest() != nil {
			continue
		}
		j := raw.job
		bound, valid, e := directRootAssignmentValid(tx, j)
		if e != nil {
			return e
		}
		if !bound || !valid {
			continue
		}
		var old, path string
		var n int
		if e = tx.QueryRow(`SELECT count(*),COALESCE(min(old.id),''),COALESCE(min(prev.path),'') FROM persistent_workspace_jobs own JOIN persistent_workspace_jobs prev ON prev.project_id=own.project_id AND prev.agent_id=own.agent_id AND prev.path=own.path JOIN jobs old ON old.id=prev.job_id WHERE own.job_id=? AND old.status='uncertain' AND old.task_id<>?`, j.ID, j.Task).Scan(&n, &old, &path); e != nil {
			return e
		}
		if n != 1 {
			continue
		}
		var root string
		if e = tx.QueryRow(`SELECT path FROM persistent_project_workspaces WHERE project_id=?`, j.Project).Scan(&root); e != nil {
			return e
		}
		// Only the exact Root-authored assignment is carried into this new turn.
		context := j.Request.Context[:0]
		for _, m := range j.Request.Context {
			if m.ID == j.Source {
				context = append(context, m)
			}
		}
		if len(context) != 1 {
			continue
		}
		j.Request.Context = context
		var sender, role, body string
		var attachments int
		if e = tx.QueryRow(`SELECT sender,role,text,(SELECT count(*) FROM message_attachments WHERE message_id=messages.id) FROM messages WHERE id=?`, j.Source).Scan(&sender, &role, &body, &attachments); e != nil {
			return e
		}
		if sender != "root" || role != "root" || context[0].Sender != sender || context[0].Role != role || context[0].Text != body || context[0].GroupRecipient != "" || len(context[0].Attachments) != 0 || attachments != 0 {
			continue
		}
		j.Request.Workspace = filepath.Join(root, "clean", j.ID)
		j.Request.IsolatedDirectAssignment = true
		j.Request.ModelSelection = false
		j.Request.ReferenceSelection = false
		j.Request.ReplanPlanRows = nil
		j.Request.ArtifactRecovery = false
		j.Request.POCoordination = false
		j.Request.CleanWorkspaceSelection = false
		j.Request.TechnicalHoldSelection = false
		j.Request.AllowTechnicalHoldResolution = false
		j.Request.Instructions = "Use only the current authenticated assignment. Preserve all holds, approvals and uncertain effects. Do not replay or propose work on any unresolved offered tracker issue. Propose only exact tracked issue work under this assignment."
		if _, e = tx.Exec(`INSERT INTO isolated_direct_assignments(job_id,uncertain_job_id,old_workspace_path,project_id,po_id,task_id,source_id) VALUES(?,?,?,?,?,?,?)`, j.ID, old, path, j.Project, j.Agent, j.Task, j.Source); e != nil {
			return e
		}
		j.Request.IsolatedReadyActions, e = isolatedReadyActions(tx, j)
		if e != nil {
			return e
		}
		payload, e := json.Marshal(j.Request)
		if e != nil {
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

func validIsolatedDirectAssignment(tx *sql.Tx, j job) (bool, bool, error) {
	if bound, valid, err := localCandidateAssignmentValid(tx, j); bound || err != nil {
		return bound, valid, err
	}
	var bound, current bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments WHERE job_id=?)`, j.ID).Scan(&bound); err != nil {
		return false, false, err
	}
	if !bound {
		return j.Request.IsolatedDirectAssignment, false, nil
	}
	if !j.Request.IsolatedDirectAssignment {
		return true, false, nil
	}
	intake, operatorBound, err := readIsolatedIntakeBinding(tx, j)
	if err != nil || operatorBound != j.Request.IsolatedOperatorIntake {
		return true, false, err
	}
	if operatorBound {
		proof, ok, err := readIsolatedIntakeProof(tx, j, intake)
		if err != nil || !ok || !validIntakeContext(j, proof) {
			return true, false, err
		}
	} else {
		_, ok, err := directRootAssignmentValid(tx, j)
		if err != nil || !ok {
			return true, false, err
		}
		if len(j.Request.Context) != 1 || j.Request.Context[0].ID != j.Source || len(j.Request.Context[0].Attachments) != 0 {
			return true, false, nil
		}
		var sender, role, body string
		var attachments int
		if err = tx.QueryRow(`SELECT sender,role,text,(SELECT count(*) FROM message_attachments WHERE message_id=messages.id) FROM messages WHERE id=?`, j.Source).Scan(&sender, &role, &body, &attachments); err != nil {
			return true, false, err
		}
		m := j.Request.Context[0]
		if sender != "root" || role != "root" || m.Sender != sender || m.Role != role || m.Text != body || m.GroupRecipient != "" || attachments != 0 {
			return true, false, nil
		}
	}

	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments m JOIN jobs old ON old.id=m.uncertain_job_id JOIN persistent_workspace_jobs p ON p.job_id=old.id AND p.path=m.old_workspace_path JOIN clean_workspace_jobs c ON c.job_id=m.job_id AND c.path=? AND c.path<>p.path AND c.blocked=0 WHERE m.job_id=? AND m.project_id=? AND m.po_id=? AND m.task_id=? AND m.source_id=? AND m.blocked=0 AND old.agent_id=m.po_id AND old.project_id=m.project_id AND old.task_id<>m.task_id)`, j.Request.Workspace, j.ID, j.Project, j.Agent, j.Task, j.Source).Scan(&current)
	return true, current, err
}

func isolatedChildAllowed(tx *sql.Tx, j job) (bool, bool, error) {
	if bound, valid, err := localCandidateWorkCurrent(tx, j); bound || err != nil {
		return bound, valid, err
	}
	if bound, ready, err := isolatedOperatorIntakeChild(tx, j); bound || err != nil {
		return bound, ready, err
	}
	var parent string
	err := tx.QueryRow(`SELECT r.plan_job_id FROM po_assignment_plan_rows r JOIN isolated_direct_assignments m ON m.job_id=r.plan_job_id WHERE r.child_task_id=?`, j.Task).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return true, false, err
	}
	var source, id string
	err = tx.QueryRow(`SELECT source,issue_id FROM project_tracked_issue_work WHERE child_task_id=? AND project_id=?`, j.Task, j.Project).Scan(&source, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	ok, err := isolatedIssueAllowed(tx, job{ID: parent, Project: j.Project}, source, id, j.Task)
	return true, ok, err
}

func isolatedIssueAllowed(tx *sql.Tx, j job, source, id, exceptChild string) (bool, error) {
	var isolated bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments WHERE job_id=?)`, j.ID).Scan(&isolated); err != nil || !isolated {
		return true, err
	}
	if source == "" || id == "" {
		return false, nil
	}
	var allowed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_tracked_issues i WHERE i.project_id=? AND i.source=? AND i.issue_id=?)
	 AND NOT EXISTS(SELECT 1 FROM jobs uncertain WHERE uncertain.project_id=? AND uncertain.agent_id=(SELECT po_id FROM projects WHERE id=?) AND uncertain.status='uncertain' AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues p WHERE p.source_id=uncertain.source_id) AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work w WHERE w.project_id=uncertain.project_id AND w.child_task_id=uncertain.task_id))
	 AND NOT EXISTS(SELECT 1 FROM po_independent_outcome_issues p JOIN jobs uncertain ON uncertain.source_id=p.source_id AND uncertain.status='uncertain' WHERE uncertain.project_id=? AND p.tracker=? AND p.issue_id=?)
	 AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work w JOIN tasks t ON t.id=w.child_task_id WHERE w.project_id=? AND w.source=? AND w.issue_id=? AND t.id<>? AND (t.status='blocked' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active') OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending') OR EXISTS(SELECT 1 FROM jobs old WHERE old.task_id=t.id AND old.status IN ('pending','submitted','running','uncertain'))))`, j.Project, source, id, j.Project, j.Project, j.Project, source, id, j.Project, source, id, exceptChild).Scan(&allowed)
	return allowed, err
}

// isolatedReadyPlanRow identifies an exact, previously authorized, ready and
// unclaimed row. The caller transfers the row atomically with the child.
func isolatedReadyPlanRow(tx *sql.Tx, j job, action runtimeapi.Action) (string, int, error) {
	if len(action.DependsOn) != 0 || action.PlanBlockedReason != "" {
		return "", 0, nil
	}
	fingerprint, err := planActionFingerprint(action)
	if err != nil {
		return "", 0, err
	}
	type candidate struct {
		job, parent    string
		ordinal, index int
		result         []byte
	}
	rows, err := querySlice(tx, `SELECT j.id,p.parent_task_id,r.ordinal,r.source_index,j.result FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id JOIN jobs j ON j.id=p.job_id JOIN direct_root_assignments d ON d.task_id=p.parent_task_id AND d.project_id=p.project_id AND d.po_id=j.agent_id JOIN direct_root_assignments current ON current.task_id=? AND current.project_id=d.project_id AND current.po_id=d.po_id AND current.goal_revision=d.goal_revision AND current.goal_status=d.goal_status WHERE p.project_id=? AND j.id<>? AND j.status='completed' AND `+admittedPlanDiagnostic+` AND r.item_key=? AND r.action_sha256=? AND r.status='pending' AND r.child_task_id IS NULL AND r.reason='' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		e := r.Scan(&c.job, &c.parent, &c.ordinal, &c.index, &c.result)
		return c, e
	}, j.Task, j.Project, j.ID, action.PlanKey, fingerprint)
	if err != nil {
		return "", 0, err
	}
	var found candidate
	n := 0
	for _, c := range rows {
		current, e := projectPlanCurrent(tx, job{ID: c.job, Task: c.parent, Project: j.Project, Agent: j.Agent})
		if e != nil {
			return "", 0, e
		}
		if !current {
			continue
		}
		result, e := decodePersistedResult(c.result)
		if e != nil || c.index < 0 || c.index >= len(result.Actions) {
			continue
		}
		saved := result.Actions[c.index]
		hash, e := planActionFingerprint(saved)
		if e != nil || hash != fingerprint || len(saved.DependsOn) != 0 || saved.PlanBlockedReason != "" {
			continue
		}
		found = c
		n++
	}
	if n != 1 {
		return "", 0, nil
	}
	return found.job, found.ordinal, nil
}

func isolatedReadyActions(tx *sql.Tx, j job) ([]runtimeapi.Action, error) {
	type saved struct {
		index  int
		result []byte
	}
	rows, err := querySlice(tx, `SELECT r.source_index,prior.result FROM po_assignment_plan_rows r JOIN po_assignment_plans p ON p.job_id=r.plan_job_id JOIN jobs prior ON prior.id=p.job_id WHERE p.project_id=? AND prior.id<>? AND prior.status='completed' AND r.status='pending' AND r.child_task_id IS NULL AND r.reason='' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256) ORDER BY r.rowid LIMIT 64`, func(r *sql.Rows) (saved, error) { var v saved; e := r.Scan(&v.index, &v.result); return v, e }, j.Project, j.ID)
	if err != nil {
		return nil, err
	}
	var out []runtimeapi.Action
	for _, v := range rows {
		result, e := decodePersistedResult(v.result)
		if e != nil || v.index < 0 || v.index >= len(result.Actions) {
			continue
		}
		a := result.Actions[v.index]
		if a.Type != "queue_work_item" || planRowShapeReason(j.Project, a) != "" || strings.TrimSpace(a.Title) == "" || strings.TrimSpace(a.Body) == "" || strings.TrimSpace(a.Recipient) == "" || a.ExternalIssueSource == "" || a.ExternalIssueID == "" || a.ExternalIssueRole == "" || a.PlanKey == "" || a.Task != "" || a.ReplyTo != "" || a.Model != "" || a.Provider != "" || a.Effort != "" || a.Category != "" || a.ModelReason != "" || a.ReuseWorkspaceJob != "" || a.CleanWorkspace || a.BacklogIssueID != "" || a.BacklogIssueRevision != "" || a.BacklogDisposition != "" || len(a.ReferenceIDs) != 0 {
			continue
		}
		prior, _, e := isolatedReadyPlanRow(tx, j, a)
		if e != nil {
			return nil, e
		}
		if prior == "" {
			continue
		}
		worker, e := resolveProjectWorkItemWorker(tx, j.Project, a.Recipient)
		if e != nil {
			return nil, e
		}
		if worker == "" {
			continue
		}
		var busy bool
		if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE agent_id=? AND kind='work' AND status='uncertain') OR EXISTS(SELECT 1 FROM one_shot_workers WHERE agent_id=? AND child_task_id IS NOT NULL) OR EXISTS(SELECT 1 FROM workspace_receipt_recoveries r JOIN jobs old ON old.id=r.job_id JOIN tasks c ON c.id=old.task_id WHERE old.agent_id=? AND c.status<>'completed')`, worker, worker, worker).Scan(&busy); e != nil {
			return nil, e
		}
		if busy {
			continue
		}
		ok, e := isolatedIssueAllowed(tx, j, a.ExternalIssueSource, a.ExternalIssueID, "")
		if e != nil {
			return nil, e
		}
		if ok {
			out = append(out, a)
		}
	}
	return out, nil
}
