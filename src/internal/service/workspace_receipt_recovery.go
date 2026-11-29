package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
)

const retainedReceiptDiagnostic = "Retained workspace identity or lease changed; inspect before any new run."

// recoverRetainedReceipt adopts only a native-completed journal after the
// specific pre-apply lease diagnostic. It never executes or applies actions.
func (s *Service) recoverRetainedReceipt(w http.ResponseWriter, r *http.Request) {
	runner, ok := s.runtimeSetup().(runtimeapi.Runner)
	if !ok {
		http.Error(w, "Native recovery unavailable", 409)
		return
	}
	s.recoverRetainedReceiptWithRunner(w, r, runner)
}

func (s *Service) recoverRetainedReceiptWithRunner(w http.ResponseWriter, r *http.Request, runner runtimeapi.Runner) {
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 2 || len(r.PostForm["id"]) != 1 || len(r.PostForm["job"]) != 1 {
		http.Error(w, "Invalid receipt request", 400)
		return
	}
	id, jobID := r.PostForm.Get("id"), r.PostForm.Get("job")
	if !continuationID.MatchString(id) || !continuationID.MatchString(jobID) {
		http.Error(w, "Invalid receipt identity", 400)
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if err := requireCurrentRow(s.db, "task", r.PathValue("id")); err != nil {
		httpFailure(w, err)
		return
	}
	var prior, priorTask string
	e := s.db.QueryRow(`SELECT r.request_id,j.task_id FROM workspace_receipt_recoveries r JOIN jobs j ON j.id=r.job_id WHERE r.job_id=?`, jobID).Scan(&prior, &priorTask)
	if e == nil {
		if prior == id && priorTask == r.PathValue("id") {
			w.WriteHeader(http.StatusAccepted)
		} else {
			http.Error(w, "Receipt already recovered", 409)
		}
		return
	}
	if !errors.Is(e, sql.ErrNoRows) {
		http.Error(w, "Receipt unavailable", 500)
		return
	}
	j, err := scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.id=? AND j.task_id=? AND j.kind='work' AND j.status='uncertain' AND j.diagnostic=? AND j.result IS NULL`, jobID, r.PathValue("id"), retainedReceiptDiagnostic))
	if err != nil {
		http.Error(w, "Receipt unavailable", 409)
		return
	}
	if err = json.Unmarshal(j.request, &j.Request); err != nil {
		http.Error(w, "Receipt unavailable", 409)
		return
	}
	if j.Request.ID != j.ID || j.Request.TaskID != j.Task || j.Request.AgentID != j.Agent || j.Request.ProjectID != j.Project || j.Request.Role != "worker" || j.Request.Kind != "work" {
		http.Error(w, "Receipt request identity mismatch", 409)
		return
	}
	if reused, e := s.validateWorkspaceReuseMode(j.ID, j.Request.Workspace, true); !reused || e != nil {
		http.Error(w, "Receipt binding unavailable", 409)
		return
	}
	result, state, err := runner.Recover(r.Context(), j.Request)
	if err != nil || state != runtimeapi.Completed || strings.TrimSpace(result.Text) == "" || len(result.Text) > 128*1024 {
		http.Error(w, "Completed native receipt unavailable", 409)
		return
	}
	for _, a := range result.Actions {
		if a.Type != "post_group" {
			http.Error(w, "Native result is not receipt-only recoverable", 409)
			return
		}
	}
	var identity string
	if err = s.db.QueryRow(`SELECT identity FROM workspace_reuse_leases WHERE job_id=?`, j.ID).Scan(&identity); err != nil {
		http.Error(w, "Receipt binding unavailable", 409)
		return
	}
	files, err := readAttachmentsWithIdentity(j.Request.Workspace, result.Attachments, identity)
	if err != nil {
		http.Error(w, "Receipt attachments unavailable", 409)
		return
	}
	err = s.write(func(tx *sql.Tx) error {
		var po, source, storedPath, storedIdentity string
		var valid int
		err := tx.QueryRow(`SELECT p.po_id,l.source_job_id,l.path,l.identity FROM jobs j JOIN workspace_reuse_leases l ON l.job_id=j.id JOIN tasks c ON c.id=j.task_id AND c.status='blocked' AND c.owner_id=j.agent_id JOIN po_work_items i ON i.child_task_id=c.id JOIN tasks parent ON parent.id=i.parent_task_id AND parent.status='assigned' JOIN projects p ON p.id=j.project_id AND p.po_id=parent.owner_id AND p.stopped=0 WHERE j.id=? AND j.task_id=? AND j.kind='work' AND j.status='uncertain' AND j.diagnostic=? AND j.result IS NULL AND j.request=? AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.id<>j.id AND x.agent_id=j.agent_id AND x.kind='work' AND (x.status IN ('submitted','running','uncertain') OR (x.status='pending' AND x.rowid<j.rowid))) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.id<>j.id AND x.task_id=c.id AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (c.id,parent.id) AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=c.id AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM workspace_receipt_recoveries rr WHERE rr.job_id=j.id OR rr.request_id=?)`, j.ID, j.Task, retainedReceiptDiagnostic, j.request, id).Scan(&po, &source, &storedPath, &storedIdentity)
		if errors.Is(err, sql.ErrNoRows) {
			return errConflict
		}
		if err != nil {
			return err
		}
		if storedPath != j.Request.Workspace || storedIdentity != identity {
			return errConflict
		}
		if err = tx.QueryRow(`SELECT count(*) FROM workspace_reuse_leases l JOIN jobs old ON old.id=l.source_job_id AND old.kind='work' AND old.status='completed' AND old.agent_id=? AND old.project_id=? JOIN project_workspace_jobs w ON w.job_id=old.id AND w.created=1 AND w.path=l.path JOIN project_workspace_roots r ON r.project_id=old.project_id AND r.path=? JOIN po_work_items orig ON orig.child_task_id=old.task_id JOIN po_work_items dest ON dest.child_task_id=? AND dest.parent_task_id=orig.parent_task_id WHERE l.job_id=? AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=old.task_id AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=old.task_id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=old.task_id AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM workspace_reuse_leases other JOIN jobs x ON x.id=other.job_id WHERE other.source_job_id=l.source_job_id AND other.job_id<>l.job_id AND x.status IN ('pending','submitted','running','uncertain'))`, j.Agent, j.Project, filepath.Dir(storedPath), j.Task, j.ID).Scan(&valid); err != nil {
			return err
		}
		if valid != 1 {
			return errConflict
		}
		resolved, e := filepath.EvalSymlinks(filepath.Dir(storedPath))
		if e != nil || resolved != filepath.Dir(storedPath) {
			return errConflict
		}
		actual, err := workspaceIdentity(storedPath)
		if err != nil || actual != identity {
			return errConflict
		}
		proven, err := workspaceSourceProven(tx, source)
		if err != nil {
			return err
		}
		if !proven {
			return errConflict
		}
		if err = tx.QueryRow(`SELECT count(*) FROM agents WHERE id=? AND role='worker' AND project_id=?`, j.Agent, j.Project).Scan(&valid); err != nil {
			return err
		}
		if valid != 1 {
			return errConflict
		}
		worker, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		owner, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE tasks SET status='review',owner_id=? WHERE id=? AND status='blocked' AND owner_id=?`, po, j.Task, j.Agent)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errConflict
		}
		receipt, err := outputMessage(tx, worker, po, j.job, result.Text, files)
		if err != nil {
			return err
		}
		res, err = tx.Exec(`UPDATE jobs SET status='completed',diagnostic='' WHERE id=? AND status='uncertain' AND diagnostic=?`, j.ID, retainedReceiptDiagnostic)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errConflict
		}
		if err = s.enqueue(tx, owner, j.Project, j.Task, receipt, "review", "Review the recovered native worker receipt. The prior postlaunch app rejection was reconciled from its completed journal; no proposed group actions were replayed. The parent approval remains unchanged."); err != nil {
			return err
		}
		var review string
		if err = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND task_id=? AND kind='review'`, receipt, j.Task).Scan(&review); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO workspace_receipt_recoveries(job_id,request_id,prior_diagnostic,receipt_id,review_job_id) VALUES(?,?,?,?,?)`, j.ID, id, retainedReceiptDiagnostic, receipt, review)
		return err
	})
	if err != nil {
		if errors.Is(err, errConflict) {
			http.Error(w, "Receipt no longer eligible", 409)
		} else {
			http.Error(w, "Receipt recovery failed", 500)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
