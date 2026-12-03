package service

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const invalidResultRootPrefix = "invalid-result-root:"

// Diagnostics whose approval turns have a dedicated operator-driven recovery.
const (
	approvalPlanningRecoveryDiagnostic = "invalid runtime result: parent task unavailable"
	approvalProgressRecoveryDiagnostic = "invalid runtime result: progress note outside PO task scope"
)

// The operator notice limits its claim to Agent Chat's own workflow actions,
// then says exactly what follows: a new Root wake, an existing Root
// follow-up, or the active hold whose owner decides.
const invalidResultOperatorText = "The project owner's decision for “%s” could not be applied: Agent Chat rejected it and applied none of its proposed workflow actions. "

const (
	invalidResultRootWoken     = "Root has been asked to follow up."
	invalidResultRootPending   = "Root already has a pending follow-up for this task."
	invalidResultRootHold      = "The task is on a hold owned by Root, which decides the next step; no new follow-up was scheduled."
	invalidResultTechnicalHold = "The task is on a technical hold that stays with the project owner, who decides the next step once the blocker is resolved; no new follow-up was scheduled."
	invalidResultLocalHold     = "The task is on a local hold that stays with the project owner, who decides the next step; no new follow-up was scheduled."
	invalidResultEscalatedHold = "The task is on a hold that awaits your or Root's decision; no new follow-up was scheduled."
)

// wakeRootForInvalidParentResult replaces the raw operator diagnostic for a
// PO decision turn on a saved-backlog parent that the app rejected before
// apply. It sends one plain operator message and, unless Root already has a
// live follow-up or the task is on an active hold, one Root task_blocked
// wake, keyed once per rejected job. Other parent rejections keep their existing path: their corrections
// and recoveries (recoverBacklogFollowup, plan-retirement corrections, the
// approval planning and progress recoveries) require the rejected job to stay
// the blocked parent's latest. It reports whether it made the rejection visible.
func (s *Service) wakeRootForInvalidParentResult(tx *sql.Tx, j job, diagnostic string) (bool, error) {
	var keyed bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?)`, invalidResultRootPrefix+j.ID).Scan(&keyed); err != nil || keyed {
		return keyed, err
	}
	if j.Request.Role != "po" || (j.Kind != "approval_approved" && j.Kind != "approval_denied") || j.Task == "" || j.Project == "" ||
		!strings.HasPrefix(diagnostic, errWorkflow.Error()+":") || diagnostic == approvalPlanningRecoveryDiagnostic || diagnostic == approvalProgressRecoveryDiagnostic {
		return false, nil
	}
	var title string
	var pending bool
	var hold string
	err := tx.QueryRow(`SELECT t.title,
		EXISTS(SELECT 1 FROM jobs w WHERE w.agent_id=? AND w.task_id=t.id AND w.kind='task_blocked' AND w.status IN ('pending','submitted','running')),
		COALESCE((SELECT CASE WHEN EXISTS(SELECT 1 FROM root_owned_holds r WHERE r.job_id=h.job_id) THEN 'root'
			WHEN EXISTS(SELECT 1 FROM po_technical_holds x WHERE x.job_id=h.job_id) THEN 'technical'
			WHEN EXISTS(SELECT 1 FROM task_local_holds l WHERE l.job_id=h.job_id) THEN 'local' ELSE 'escalated' END
			FROM task_holds h WHERE h.task_id=t.id AND h.status='active' ORDER BY h.rowid DESC LIMIT 1),'')
		FROM tasks t JOIN agents a ON a.id=t.owner_id AND a.role='po' AND a.project_id=t.project_id
		WHERE t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='blocked'
		AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.child_task_id=t.id)
		AND EXISTS(SELECT 1 FROM backlog_snapshots b WHERE b.parent_id=t.id AND b.project_id=t.project_id AND b.po_id=t.owner_id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='job' AND r.id=?))`,
		root, j.Task, j.Project, j.Agent, j.ID).Scan(&title, &pending, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(`SAVEPOINT invalid_result_root`); err != nil {
		return false, err
	}
	next := invalidResultRootWoken
	switch {
	case pending:
		next = invalidResultRootPending
	case hold == "root":
		next = invalidResultRootHold
	case hold == "technical":
		next = invalidResultTechnicalHold
	case hold == "local":
		next = invalidResultLocalHold
	case hold != "":
		next = invalidResultEscalatedHold
	}
	err = func() error {
		notice := newID()
		if err := addMessage(tx, notice, "service", operator, "system", strings.Replace(invalidResultOperatorText, "%s", title, 1)+next, j.Project, j.Task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)`, invalidResultRootPrefix+j.ID, notice, j.Project); err != nil {
			return err
		}
		if next != invalidResultRootWoken {
			return nil
		}
		source := newID()
		if err := addMessage(tx, source, "service", root, "system", "A project owner turn on this task (job "+j.ID+") was rejected before apply; Agent Chat applied none of its proposed workflow actions. "+diagnostic, j.Project, j.Task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.enqueue(tx, manager, j.Project, j.Task, source, "task_blocked", "A project owner decision for this task was rejected by the app before apply, so the task is blocked. The source is a service record, not a PO request. Explain the recorded rejection from task records and ask only a decision the records actually require; do not replay the rejected actions, invent details or ask a generic question.")
	}()
	if err != nil && (errors.Is(err, errConflict) || errors.Is(err, errWorkflow)) {
		if _, e := tx.Exec(`ROLLBACK TO invalid_result_root`); e != nil {
			return false, e
		}
		_, e := tx.Exec(`RELEASE invalid_result_root`)
		return false, e
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`RELEASE invalid_result_root`)
	return err == nil, err
}

const invalidRootResultText = "Root could not act on your message: Agent Chat rejected Root's response because %s and applied none of its proposed workflow actions. No follow-up has been scheduled; send the request again if you still need it."

// invalidResultReason restates a rejection in plain words. Attachment
// rejections name agent-supplied files, so they get no detail line; any other
// rule's app-authored reason follows as one bounded technical detail.
func invalidResultReason(diagnostic string) (reason, detail string) {
	detail = strings.TrimPrefix(diagnostic, errWorkflow.Error()+": ")
	switch {
	case strings.HasPrefix(detail, `attachment "`) && strings.HasSuffix(detail, ": path is outside the workspace"):
		return "a file it tried to attach was outside its workspace", ""
	case strings.HasPrefix(detail, `attachment "`):
		return "a file it tried to attach could not be used", ""
	}
	if len(detail) > 240 {
		end := 237
		for end > 0 && !utf8.RuneStart(detail[end]) {
			end--
		}
		detail = detail[:end] + "…"
	}
	return "its response broke an app rule", strings.ToValidUTF8(detail, "�")
}

// explainInvalidRootResult gives the operator one plain terminal message for
// a rejected taskless Root turn on an operator message instead of the raw
// diagnostic. Root is not woken for its own rejected turn. The message id is
// derived from the job, so a repeated completion adds nothing.
func explainInvalidRootResult(tx *sql.Tx, j job, diagnostic string) (bool, error) {
	if j.Agent != root || j.Kind != "operator_message" || j.Task != "" || !strings.HasPrefix(diagnostic, errWorkflow.Error()+":") {
		return false, nil
	}
	sum := sha256.Sum256([]byte(invalidResultRootPrefix + j.ID))
	sum[6] = sum[6]&0x0f | 0x50
	sum[8] = sum[8]&0x3f | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id=?)`, id).Scan(&exists); err != nil || exists {
		return exists, err
	}
	reason, detail := invalidResultReason(diagnostic)
	text := fmt.Sprintf(invalidRootResultText, reason)
	if detail != "" {
		text += "\nTechnical detail: " + detail
	}
	return true, addMessage(tx, id, "service", operator, "system", text, j.Project, j.Task)
}
