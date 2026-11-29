package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"agentchat/src/internal/runtimeapi"
)

type parentAttachmentSecond struct {
	parentAttachmentRecovery
	failed, evidence string
}

// A second attempt is explicit and available only for the exact clean first
// correction whose sole applied app action was a uniquely identified progress note.
func (s *Service) parentAttachmentSecondEligible(tx *sql.Tx, task, first, evidence, current string) (out parentAttachmentSecond, ok bool, err error) {
	var source, project, po, assignment, revision, failed, originalEvidence string
	var result []byte
	var settled, sourceSeq int64
	err = tx.QueryRow(`SELECT j.source_id,j.project_id,j.agent_id,c.assignment_id,c.goal_revision,c.failed_job_id,c.evidence_id,j.result,t.settled_at,m.seq FROM jobs j JOIN po_parent_attachment_corrections c ON c.source_id=j.source_id AND c.task_id=j.task_id JOIN job_timing t ON t.job_id=j.id AND t.settled_at IS NOT NULL JOIN messages m ON m.id=j.source_id AND m.sender='operator' AND m.recipient=j.agent_id AND m.role='operator' AND m.task_id=j.task_id AND m.project_id=j.project_id WHERE j.id=? AND j.task_id=? AND j.kind='po_followup' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND j.result IS NOT NULL AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)`, first, task).Scan(&source, &project, &po, &assignment, &revision, &failed, &originalEvidence, &result, &settled, &sourceSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return
	}
	if evidence != originalEvidence {
		return out, false, nil
	}
	rec, valid, err := s.parentAttachmentEligible(tx, task, failed, evidence, current, first, true)
	if err != nil {
		return out, false, err
	}
	if !valid || rec.project != project || rec.po != po || rec.assignment != assignment || rec.revision != revision {
		return out, false, nil
	}
	inspector, yes := s.runtimeSetup().(runtimeapi.StrictProgressOnlyInspector)
	if !yes {
		return out, false, nil
	}
	type note struct{ id, body string }
	notes, err := querySlice(tx, `SELECT m.id,m.text FROM po_explicit_progress x JOIN messages m ON m.id=x.message_id WHERE m.project_id=? AND m.task_id=? AND m.sender=? AND m.recipient='root' AND m.role='po' AND m.room_id=? AND m.seq>? ORDER BY m.seq LIMIT 17`, func(r *sql.Rows) (note, error) { var n note; e := r.Scan(&n.id, &n.body); return n, e }, project, task, po, directRoom(po, root), sourceSeq)
	if err != nil {
		return out, false, err
	}
	if len(notes) > 16 {
		return out, false, nil
	}
	matches := 0
	for _, n := range notes {
		if inspector.IsStrictProgressOnly(context.Background(), result, project, n.body) {
			matches++
		}
	}
	if matches != 1 {
		return out, false, nil
	}
	var conflicts int
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id JOIN jobs first ON first.id=? WHERE i.parent_task_id=? AND j.kind='work' AND j.rowid>first.rowid)+(SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=? AND j.status='uncertain')+(SELECT count(*) FROM task_holds h JOIN jobs j ON j.id=h.job_id JOIN jobs first ON first.id=? WHERE h.task_id=? AND j.rowid>=first.rowid)+(SELECT count(*) FROM approvals ap JOIN approval_deliveries d ON d.approval_id=ap.id JOIN messages m ON m.id=d.message_id WHERE ap.task_id=? AND m.seq>?)`, first, task, task, first, task, task, sourceSeq).Scan(&conflicts)
	if err != nil {
		return out, false, err
	}
	if conflicts != 0 {
		return out, false, nil
	}
	out = parentAttachmentSecond{parentAttachmentRecovery: rec, failed: failed, evidence: evidence}
	return out, true, nil
}

func (s *Service) recoverParentAttachmentAgain(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 3 || len(r.PostForm["id"]) != 1 || len(r.PostForm["job"]) != 1 || len(r.PostForm["evidence"]) != 1 {
		http.Error(w, "Invalid correction request", 400)
		return
	}
	id, first, evidence, task := r.PostForm.Get("id"), r.PostForm.Get("job"), r.PostForm.Get("evidence"), r.PathValue("id")
	if !continuationID.MatchString(id) || !continuationID.MatchString(first) || !continuationID.MatchString(evidence) || !continuationID.MatchString(task) {
		http.Error(w, "Invalid correction identity", 400)
		return
	}
	err := s.writeCurrentRow("task", task, func(tx *sql.Tx) error {
		var oldTask, oldFirst, oldEvidence string
		e := tx.QueryRow(`SELECT task_id,first_job_id,evidence_id FROM po_parent_attachment_second_corrections WHERE source_id=?`, id).Scan(&oldTask, &oldFirst, &oldEvidence)
		if e == nil {
			if oldTask == task && oldFirst == first && oldEvidence == evidence {
				return nil
			}
			return errConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var used int
		if e = tx.QueryRow(`SELECT (SELECT count(*) FROM messages WHERE id=?)+(SELECT count(*) FROM po_parent_attachment_second_corrections WHERE first_job_id=?)`, id, first).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return errConflict
		}
		rec, ok, e := s.parentAttachmentSecondEligible(tx, task, first, evidence, "")
		if e != nil {
			return e
		}
		if !ok {
			return errConflict
		}
		if e = addMessage(tx, id, operator, rec.po, "operator", "The operator selected one further correction using the same exact Root feedback.", rec.project, task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_parent_attachment_second_corrections(source_id,task_id,first_job_id,failed_job_id,evidence_id,assignment_id,goal_revision) VALUES(?,?,?,?,?,?,?)`, id, task, first, rec.failed, evidence, rec.assignment, rec.revision); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,note_id) VALUES(?,?,1,'assigned',?,?)`, id, first, rec.assignment, id); e != nil {
			return e
		}
		po, e := getAgent(tx, rec.po)
		if e != nil {
			return e
		}
		return s.enqueue(tx, po, rec.project, task, id, "po_followup", "The first correction recorded progress only. Use the same pinned assignment and selected Root feedback for one fresh scoped decision. The blocked parent and false ordinary continuation flags are expected in this authorized recovery turn; do not seek another continuation for those flags. Your own authorized queue_work_item can atomically reopen this blocked parent when ordinary checks pass. Do not bypass other holds, approvals, uncertain work or production stops; do not replay or reattach rejected output.")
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
