package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type parentAttachmentRecovery struct{ project, po, assignment, revision string }

var errParentAttachmentStale = errors.New("selected-feedback correction authority changed")

// parentAttachmentEligible accepts only a completed, pre-apply file-path
// rejection and the exact subsequently authenticated Root evidence handoff.
func (s *Service) parentAttachmentEligible(tx *sql.Tx, task, failed, evidence, current, first string, blocked bool) (out parentAttachmentRecovery, ok bool, err error) {
	var status, diagnostic, source, agent string
	var payload []byte
	var settled int64
	err = tx.QueryRow(`SELECT p.id,p.po_id,r.revision FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0 JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id JOIN project_goals g ON g.project_id=p.id AND g.status='active' JOIN project_goal_revisions r ON r.project_id=p.id JOIN task_origins o ON o.task_id=t.id JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id=? WHERE t.id=? AND t.status=? AND NOT EXISTS(SELECT 1 FROM po_work_items WHERE child_task_id=t.id) AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=t.id) OR (x.kind='agent' AND x.id=p.po_id))`, directRoom(operator, root), task, map[bool]string{true: "blocked", false: "assigned"}[blocked]).Scan(&out.project, &out.po, &out.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return
	}
	err = tx.QueryRow(`SELECT j.status,COALESCE(j.diagnostic,''),j.source_id,j.agent_id,j.result,t.settled_at FROM jobs j JOIN job_timing t ON t.job_id=j.id AND t.settled_at IS NOT NULL WHERE j.id=? AND j.task_id=? AND j.project_id=? AND j.kind='po_followup' AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id)`, failed, task, out.project).Scan(&status, &diagnostic, &source, &agent, &payload, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return
	}
	if status != "completed" || agent != out.po || len(payload) == 0 {
		return out, false, nil
	}
	// This exact diagnostic is generated only by readAttachments before
	// applyResult; complete records the result but applies no actions.
	const prefix = "invalid runtime result: attachment "
	const suffix = ": path is outside the workspace"
	if !strings.HasPrefix(diagnostic, prefix) || !strings.HasSuffix(diagnostic, suffix) {
		return out, false, nil
	}
	quoted := strings.TrimSuffix(strings.TrimPrefix(diagnostic, prefix), suffix)
	name, e := strconv.Unquote(quoted)
	if e != nil || name == "" || len(name) > 240 || strconv.Quote(name) != quoted {
		return out, false, nil
	}
	out.assignment, err = s.poAssignmentSource(tx, job{ID: failed, Task: task, Project: out.project}, out.po)
	if errors.Is(err, errWorkflow) {
		return out, false, nil
	}
	if err != nil {
		return
	}
	var rootAssignment int
	err = tx.QueryRow(`SELECT count(*) FROM jobs a JOIN messages m ON m.id=a.source_id WHERE a.kind='assignment' AND a.status='completed' AND COALESCE(a.diagnostic,'')='' AND a.task_id=? AND a.project_id=? AND a.agent_id=? AND m.id=? AND m.sender='root' AND m.recipient=? AND m.role='root' AND m.room_id=? AND m.task_id=a.task_id AND m.project_id=a.project_id`, task, out.project, out.po, out.assignment, out.po, directRoom(root, out.po)).Scan(&rootAssignment)
	if err != nil || rootAssignment != 1 {
		return out, false, err
	}
	var provenance, conflicts, evidenceOK int
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM po_followups f JOIN messages m ON m.id=f.source_id JOIN jobs prior ON prior.id=f.trigger_id WHERE f.source_id=? AND f.phase='assigned' AND f.assignment_id=? AND m.task_id=? AND m.project_id=? AND m.recipient=? AND prior.task_id=m.task_id AND prior.project_id=m.project_id AND prior.agent_id=? AND prior.status='completed' AND COALESCE(prior.diagnostic,'')=''), (SELECT count(*) FROM jobs WHERE task_id=? AND id<>? AND status IN ('pending','submitted','running','uncertain'))+(SELECT count(*) FROM task_holds WHERE task_id=? AND status='active')+(SELECT count(*) FROM approvals WHERE task_id=? AND status='pending')+(SELECT count(*) FROM task_holds WHERE job_id=?)+(SELECT count(*) FROM po_followups f WHERE f.trigger_id=? AND NOT EXISTS(SELECT 1 FROM po_parent_attachment_corrections c WHERE c.source_id=f.source_id AND c.failed_job_id=f.trigger_id)), (SELECT count(*) FROM root_evidence_handoffs h JOIN messages m ON m.id=h.message_id AND m.project_id=h.project_id AND m.sender='root' AND m.role='root' AND m.recipient=? AND m.room_id=? JOIN messages origin ON origin.id=h.source_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id=? WHERE h.message_id=? AND h.project_id=? AND m.at>=?)`, source, out.assignment, task, out.project, out.po, out.po, task, current, task, task, failed, failed, out.po, directRoom(root, out.po), directRoom(operator, root), evidence, out.project, settled).Scan(&provenance, &conflicts, &evidenceOK)
	if err != nil {
		return
	}
	if provenance != 1 || conflicts != 0 || evidenceOK != 1 {
		return out, false, nil
	}
	var later int
	err = tx.QueryRow(`SELECT count(*) FROM jobs newer JOIN jobs old ON old.id=? WHERE newer.task_id=old.task_id AND newer.agent_id=old.agent_id AND newer.kind IN ('assignment','po_continue','po_followup') AND newer.rowid>old.rowid AND newer.id<>? AND newer.id<>?`, failed, current, first).Scan(&later)
	if err != nil {
		return
	}
	return out, later == 0, nil
}

func (s *Service) recoverParentAttachment(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 3 || len(r.PostForm["id"]) != 1 || len(r.PostForm["job"]) != 1 || len(r.PostForm["evidence"]) != 1 {
		http.Error(w, "Invalid correction request", 400)
		return
	}
	id, failed, evidence, task := r.PostForm.Get("id"), r.PostForm.Get("job"), r.PostForm.Get("evidence"), r.PathValue("id")
	if !continuationID.MatchString(id) || !continuationID.MatchString(failed) || !continuationID.MatchString(evidence) || !continuationID.MatchString(task) {
		http.Error(w, "Invalid correction identity", 400)
		return
	}
	err := s.writeCurrentRow("task", task, func(tx *sql.Tx) error {
		var oldTask, oldJob, oldEvidence string
		e := tx.QueryRow(`SELECT task_id,failed_job_id,evidence_id FROM po_parent_attachment_corrections WHERE source_id=?`, id).Scan(&oldTask, &oldJob, &oldEvidence)
		if e == nil {
			if oldTask == task && oldJob == failed && oldEvidence == evidence {
				return nil
			}
			return errConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var used int
		if e = tx.QueryRow(`SELECT count(*) FROM messages WHERE id=?`, id).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return errConflict
		}
		if e = tx.QueryRow(`SELECT count(*) FROM po_parent_attachment_corrections WHERE failed_job_id=?`, failed).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return errConflict
		}
		rec, ok, e := s.parentAttachmentEligible(tx, task, failed, evidence, "", "", true)
		if e != nil {
			return e
		}
		if !ok {
			return errConflict
		}
		if e = addMessage(tx, id, operator, rec.po, "operator", "The operator selected the exact Root feedback for a fresh correction of the rejected parent turn.", rec.project, task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_parent_attachment_corrections(source_id,task_id,failed_job_id,evidence_id,assignment_id,goal_revision) VALUES(?,?,?,?,?,?)`, id, task, failed, evidence, rec.assignment, rec.revision); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,note_id) VALUES(?,?,1,'assigned',?,?)`, id, failed, rec.assignment, id); e != nil {
			return e
		}
		po, e := getAgent(tx, rec.po)
		if e != nil {
			return e
		}
		return s.enqueue(tx, po, rec.project, task, id, "po_followup", "The prior parent output was rejected before any actions applied. Use only the pinned original assignment and selected authenticated Root feedback for a fresh scoped decision. The blocked parent and false ordinary continuation flags are expected in this authorized recovery turn; do not seek another continuation for those flags. Your own authorized queue_work_item can atomically reopen this blocked parent when its ordinary checks pass; do not bypass any other holds, approvals, uncertain work or production stops. Do not replay the rejected output or reattach its files.")
	})
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errAbsent) {
			http.Error(w, "Correction unavailable", 409)
		} else {
			http.Error(w, "Correction failed", 500)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
	s.signal()
}

func (s *Service) parentAttachmentCorrectionValid(tx *sql.Tx, j job) (bool, bool, error) {
	var failed, evidence, revision, first string
	err := tx.QueryRow(`SELECT failed_job_id,evidence_id,goal_revision,'' FROM po_parent_attachment_corrections WHERE source_id=? AND task_id=? UNION ALL SELECT failed_job_id,evidence_id,goal_revision,first_job_id FROM po_parent_attachment_second_corrections WHERE source_id=? AND task_id=?`, j.Source, j.Task, j.Source, j.Task).Scan(&failed, &evidence, &revision, &first)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	var rec parentAttachmentRecovery
	var ok bool
	if first == "" {
		rec, ok, err = s.parentAttachmentEligible(tx, j.Task, failed, evidence, j.ID, "", true)
	} else {
		var second parentAttachmentSecond
		second, ok, err = s.parentAttachmentSecondEligible(tx, j.Task, first, evidence, j.ID)
		rec = second.parentAttachmentRecovery
	}
	return true, ok && rec.project == j.Project && rec.po == j.Agent && rec.revision == revision, err
}

func (s *Service) parentAttachmentCorrectionContext(tx *sql.Tx, a agent, project, task, source, applying string) ([]runtimeapi.Message, error) {
	var failed, evidence, assignment, revision, first string
	if err := tx.QueryRow(`SELECT failed_job_id,evidence_id,assignment_id,goal_revision,'' FROM po_parent_attachment_corrections WHERE source_id=? AND task_id=? UNION ALL SELECT failed_job_id,evidence_id,assignment_id,goal_revision,first_job_id FROM po_parent_attachment_second_corrections WHERE source_id=? AND task_id=?`, source, task, source, task).Scan(&failed, &evidence, &assignment, &revision, &first); err != nil {
		return nil, err
	}
	var rec parentAttachmentRecovery
	var ok bool
	var err error
	if first == "" {
		rec, ok, err = s.parentAttachmentEligible(tx, task, failed, evidence, applying, "", true)
	} else {
		var second parentAttachmentSecond
		second, ok, err = s.parentAttachmentSecondEligible(tx, task, first, evidence, applying)
		rec = second.parentAttachmentRecovery
	}
	if err != nil {
		return nil, err
	}
	if !ok || rec.project != project || rec.po != a.ID || rec.revision != revision {
		return nil, fmt.Errorf("%w: correction authority changed", errWorkflow)
	}
	var out []runtimeapi.Message
	for _, id := range []string{assignment, source, evidence} {
		var m runtimeapi.Message
		if err := tx.QueryRow(`SELECT id,sender,role,text FROM messages WHERE id=?`, id).Scan(&m.ID, &m.Sender, &m.Role, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
