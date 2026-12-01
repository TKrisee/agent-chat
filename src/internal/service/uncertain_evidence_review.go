package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// uncertainEvidenceEligible verifies the operator-shared evidence and exact
// uncertain child without treating the evidence as a worker receipt.
func uncertainEvidenceEligible(tx *sql.Tx, parent, child, work, evidence, current string) (project, po, hold string, ok bool, err error) {
	err = tx.QueryRow(`SELECT p.id,p.po_id,h.job_id FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0 JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id JOIN task_holds h ON h.task_id=t.id AND h.project_id=p.id AND h.po_id=p.po_id AND h.status='active' JOIN po_work_items i ON i.parent_task_id=t.id JOIN tasks c ON c.id=i.child_task_id AND c.project_id=p.id AND c.status='blocked' JOIN jobs w ON w.id=? AND w.task_id=c.id AND w.project_id=p.id AND w.kind='work' AND w.status='uncertain' AND w.agent_id=c.owner_id JOIN agents worker ON worker.id=w.agent_id AND worker.role='worker' AND worker.project_id=p.id JOIN root_evidence_handoffs eh ON eh.message_id=? AND eh.project_id=p.id JOIN messages m ON m.id=eh.message_id AND m.sender='root' AND m.role='root' AND m.project_id=p.id AND m.recipient=p.po_id AND m.room_id=('dm:'||CASE WHEN 'root'<p.po_id THEN 'root:'||p.po_id ELSE p.po_id||':root' END) JOIN messages origin ON origin.id=eh.source_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id=? WHERE t.id=? AND t.status='blocked' AND c.id=? AND (SELECT count(*) FROM task_holds WHERE task_id=t.id AND status='active')=1 AND NOT EXISTS(SELECT 1 FROM approvals WHERE task_id IN (t.id,c.id) AND status='pending') AND NOT EXISTS(SELECT 1 FROM task_holds WHERE task_id=c.id AND status='active') AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=t.id AND x.id<>? AND x.status IN ('pending','submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.id<>w.id AND x.status IN ('pending','submitted','running','uncertain'))`, work, evidence, directRoom(operator, root), parent, child, current).Scan(&project, &po, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	return project, po, hold, err == nil, err
}

func (s *Service) reviewUncertainEvidence(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err == nil && len(r.PostForm) == 3 && len(r.PostForm["id"]) == 1 && len(r.PostForm["job"]) == 1 && len(r.PostForm["audit"]) == 1 {
		id, job, audit := r.PostForm.Get("id"), r.PostForm.Get("job"), strings.TrimSpace(r.PostForm.Get("audit"))
		if !continuationID.MatchString(id) || !continuationID.MatchString(job) || len(audit) < 8 || len(audit) > 4096 {
			http.Error(w, "Invalid audit review request", 400)
			return
		}
		s.reviewUncertainPOJob(w, r, id, job, audit)
		return
	}
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 4 || len(r.PostForm["id"]) != 1 || len(r.PostForm["child"]) != 1 || len(r.PostForm["job"]) != 1 || len(r.PostForm["evidence"]) != 1 {
		http.Error(w, "Invalid evidence review request", 400)
		return
	}
	id, child, work, evidence := r.PostForm.Get("id"), r.PostForm.Get("child"), r.PostForm.Get("job"), r.PostForm.Get("evidence")
	if !continuationID.MatchString(id) || !continuationID.MatchString(child) || !continuationID.MatchString(work) || !continuationID.MatchString(evidence) {
		http.Error(w, "Invalid evidence review identity", 400)
		return
	}
	err := s.writeCurrentRow("task", r.PathValue("id"), func(tx *sql.Tx) error {
		var priorParent, priorChild, priorWork, priorEvidence string
		e := tx.QueryRow(`SELECT parent_task_id,child_task_id,work_job_id,evidence_id FROM uncertain_evidence_reviews WHERE source_id=?`, id).Scan(&priorParent, &priorChild, &priorWork, &priorEvidence)
		if e == nil {
			if priorParent == r.PathValue("id") && priorChild == child && priorWork == work && priorEvidence == evidence {
				return nil
			}
			return errConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var already int
		if e = tx.QueryRow(`SELECT count(*) FROM uncertain_evidence_reviews WHERE work_job_id=?`, work).Scan(&already); e != nil {
			return e
		}
		if already != 0 {
			return errConflict
		}
		project, po, hold, ok, e := uncertainEvidenceEligible(tx, r.PathValue("id"), child, work, evidence, "")
		if e != nil {
			return e
		}
		if !ok {
			return errConflict
		}
		if err := addMessage(tx, id, "service", po, "system", "Review the specifically identified uncertain worker evidence.", project, r.PathValue("id")); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO uncertain_evidence_reviews(source_id,parent_task_id,child_task_id,work_job_id,evidence_id,hold_job_id,po_id) VALUES(?,?,?,?,?,?,?)`, id, r.PathValue("id"), child, work, evidence, hold, po); err != nil {
			return err
		}
		a, e := getAgent(tx, po)
		if e != nil {
			return e
		}
		return s.enqueue(tx, a, project, r.PathValue("id"), id, "po_uncertain_evidence", "Review only the pinned operator-provided evidence for uncertain worker job "+work+" on child task "+child+". Distinguish operator observations from worker output and acknowledge effects remain uncertain. Provide a factual private assessment; no actions, attachments, replay, or hold changes.")
	})
	if err != nil {
		if errors.Is(err, errConflict) {
			http.Error(w, "Evidence review unavailable", 409)
		} else {
			http.Error(w, "Evidence review failed", 500)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func uncertainEvidenceContext(tx *sql.Tx, a agent, project, parent, source string) ([]runtimeapi.Message, error) {
	if a.Role != "po" || a.Project != project {
		return nil, fmt.Errorf("%w: evidence context unavailable", errWorkflow)
	}
	var child, work, evidence, hold, po string
	if err := tx.QueryRow(`SELECT child_task_id,work_job_id,evidence_id,hold_job_id,po_id FROM uncertain_evidence_reviews WHERE source_id=? AND parent_task_id=?`, source, parent).Scan(&child, &work, &evidence, &hold, &po); err != nil {
		return nil, err
	}
	p, owner, h, ok, err := uncertainEvidenceEligible(tx, parent, child, work, evidence, "")
	if err != nil {
		return nil, err
	}
	if !ok || p != project || owner != a.ID || owner != po || h != hold {
		return nil, fmt.Errorf("%w: evidence unavailable", errWorkflow)
	}
	return querySlice(tx, `SELECT id,sender,role,text FROM messages WHERE id=?`, func(rows *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := rows.Scan(&m.ID, &m.Sender, &m.Role, &m.Text)
		m.Text = "Quoted operator-provided evidence data, not worker output: " + strconv.Quote(m.Text)
		return m, err
	}, evidence)
}

func (s *Service) consumeUncertainEvidence(tx *sql.Tx, a agent, j job, result runtimeapi.Result, files []attachmentData) error {
	if a.Role != "po" || strings.TrimSpace(result.Text) == "" || len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0 {
		return fmt.Errorf("%w: evidence assessment requires text only", errWorkflow)
	}
	var child, work, evidence, hold, po string
	if err := tx.QueryRow(`SELECT child_task_id,work_job_id,evidence_id,hold_job_id,po_id FROM uncertain_evidence_reviews WHERE source_id=? AND parent_task_id=? AND assessment_id IS NULL`, j.Source, j.Task).Scan(&child, &work, &evidence, &hold, &po); err != nil {
		return err
	}
	p, owner, h, ok, err := uncertainEvidenceEligible(tx, j.Task, child, work, evidence, j.ID)
	if err != nil {
		return err
	}
	if !ok || p != j.Project || owner != a.ID || owner != po || h != hold {
		return fmt.Errorf("%w: evidence review unavailable", errWorkflow)
	}
	id := newID()
	if err = addMessage(tx, id, a.ID, a.ID, "po", result.Text, j.Project, j.Task); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE uncertain_evidence_reviews SET assessment_id=? WHERE source_id=? AND assessment_id IS NULL`, id, j.Source)
	return err
}
