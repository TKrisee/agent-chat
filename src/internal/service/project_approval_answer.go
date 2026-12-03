package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func linkProjectApprovalAnswer(tx *sql.Tx, approval, source, status, note string) error {
	var card string
	err := tx.QueryRow(`SELECT d.message_id FROM approval_deliveries d WHERE d.approval_id=?
		AND EXISTS(SELECT 1 FROM project_approval_subjects subject WHERE subject.approval_id=d.approval_id)`, approval).Scan(&card)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, source, card); err != nil {
		return err
	}
	if status == "approved" && note != "" {
		_, err = tx.Exec(`INSERT INTO project_approval_answers(approval_id,source_id) VALUES(?,?)`, approval, source)
	}
	return err
}

const readProjectApprovalAnswer = `SELECT a.id FROM project_approval_answers b
 JOIN approvals a ON a.id=b.approval_id AND a.status='approved'
 JOIN approval_deliveries card ON card.approval_id=a.id
 JOIN message_replies quote ON quote.message_id=b.source_id AND quote.parent_id=card.message_id
 JOIN messages m ON m.id=b.source_id AND m.task_id=a.task_id AND m.project_id=a.project_id
  AND m.sender='operator' AND m.recipient=a.requested_by AND m.role='operator'
  AND m.room_id=CASE WHEN a.requested_by<'operator' THEN 'dm:'||a.requested_by||':operator' ELSE 'dm:operator:'||a.requested_by END
 JOIN projects p ON p.id=a.project_id AND p.po_id=a.requested_by
 WHERE b.source_id=? AND a.requested_by=? AND a.project_id=? AND a.task_id=?`

func projectApprovalAnswerGuidance(tx *sql.Tx, req *runtimeapi.Request, source string) error {
	var approval string
	err := tx.QueryRow(readProjectApprovalAnswer, source, req.AgentID, req.ProjectID, req.TaskID).Scan(&approval)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	children, err := querySlice(tx, `SELECT t.id,t.title,COALESCE(m.text,'') FROM project_approval_subjects subject
	 JOIN tasks t ON t.id=subject.child_id JOIN jobs j ON j.task_id=t.id AND j.kind='work'
	 JOIN messages m ON m.id=j.source_id WHERE subject.approval_id=? ORDER BY t.rowid`, func(r *sql.Rows) (string, error) {
		var id, title, brief string
		err := r.Scan(&id, &title, &brief)
		return fmt.Sprintf("%s title=%s original brief=%s", id, snapshotQuote(title, 160), snapshotQuote(brief, 768)), err
	}, approval)
	if err != nil {
		return err
	}
	req.ProjectApprovalAnswer = true
	req.Instructions += "\n\nAssess the exact authenticated note for card " + approval +
		". Return one assess_project_approval action per exact affected child, with project set, task set to the child UUID and one body value: retain_original if the original brief already covers the answer; revise_within_grant if the operator note itself supplies a complete revision within the original granted scope and is appropriate to share with this exact worker; or needs_revision if permission, shareability, or the needed change is unclear. For revise_within_grant the service preserves the original brief and adds only the exact note as a bounded revision. Leave other fields empty. Do not dispatch, write new instructions, repeat private material in your report, or attach files. Summarize any unresolved prerequisite for the operator.\n" + strings.Join(children, "\n")
	return nil
}

func (s *Service) assessProjectApprovalAnswer(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if !runtimeapi.ProjectApprovalAssessmentAllowed(j.Request) || len(files) > 0 || len(result.Attachments) > 0 ||
		len(result.Actions) == 0 || len(result.Actions) > 32 {
		return workItemPlanning("qualified product answer requires scoped child assessments without dispatch or attachments")
	}
	var approval string
	if err := tx.QueryRow(readProjectApprovalAnswer, j.Source, j.Agent, j.Project, j.Task).Scan(&approval); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return workItemPlanning("qualified project approval authority changed")
		}
		return err
	}
	var expected int
	if err := tx.QueryRow("SELECT count(*) FROM project_approval_subjects WHERE approval_id=?", approval).Scan(&expected); err != nil {
		return err
	}
	if len(result.Actions) != expected {
		return workItemPlanning("assess every affected child exactly once")
	}
	ready, revised, revision := 0, 0, 0
	for _, a := range result.Actions {
		if !runtimeapi.ProjectApprovalAssessmentShape(a) || a.Project != j.Project || !clientID.MatchString(a.Task) {
			return workItemPlanning("assessment requires exact child and unchanged or revised disposition")
		}

		work, err := querySlice(tx, projectApprovalCandidates+` AND t.id=? AND EXISTS(
			SELECT 1 FROM project_approval_subjects subject WHERE subject.approval_id=? AND subject.child_id=t.id)`,
			scanProjectApprovalWork, j.Task, j.Project, j.Agent, a.Task, approval)
		if err != nil {
			return err
		}
		if len(work) != 1 {
			return workItemPlanning("affected work is no longer the exact untouched assignment")
		}
		var original []byte
		switch a.Body {
		case "retain_original":
			ready++
		case "revise_within_grant":
			original, err = reviseUntouchedApprovedWork(tx, work[0], approval, j.Source)
			if err != nil {
				return err
			}
			revised++
		case "needs_revision":
			revision++
		}
		_, err = tx.Exec(`INSERT INTO project_approval_assessments(approval_id,child_id,job_id,decision,original_request) VALUES(?,?,?,?,?)`,
			approval, a.Task, j.ID, a.Body, original)
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(result.Text) != "" {
		if err := operatorRootNotice(tx, j.Project, j.Task, "The project owner assessed the qualified answer: "+strings.TrimSpace(result.Text)); err != nil {
			return err
		}
	}
	return workflowNotice(tx, j.Project, "project-approval-assessed:"+approval,
		fmt.Sprintf("The project owner assessed the exact qualified answer on %d existing work items. %d can continue under their original briefs and %d with the approved constraint within the original grant. %d need a verified revised brief and remain fenced.", ready+revised+revision, ready, revised, revision))
}

// The old request had no invocation or native receipt. Keep the exact old
// assignment source and preimage; only the authenticated answer may revise it.
func reviseUntouchedApprovedWork(tx *sql.Tx, work projectApprovalWork, approval, answer string) ([]byte, error) {
	var note string
	err := tx.QueryRow(`SELECT n.note FROM approval_decision_notes n JOIN project_approval_answers a ON a.approval_id=n.approval_id
		WHERE a.approval_id=? AND a.source_id=?`, approval, answer).Scan(&note)
	if err != nil || note == "" {
		return nil, workItemPlanning("authenticated qualification note is unavailable")
	}
	raw := rawJob{}
	if err = tx.QueryRow("SELECT request FROM jobs WHERE id=?", work.job).Scan(&raw.request); err != nil {
		return nil, err
	}
	if err = raw.decodeRequest(); err != nil {
		return nil, err
	}
	r := raw.job.Request
	if r.ID != work.job || r.AgentID != work.worker || r.TaskID != work.child || r.Kind != "work" || r.Role != "worker" {
		return nil, workItemPlanning("exact worker request identity changed")
	}
	r.Instructions += fmt.Sprintf("\n\nAuthenticated operator answer %s to product decision %s, scoped to this work by its project owner (quoted): %q\nUse the note only to qualify this original assignment within its existing authority, workspace, and dependencies. If it calls for anything outside that authority or leaves a conflict unresolved, stop and give the project owner the exact prerequisite.", answer, approval, note)
	request, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	update, err := tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND source_id=? AND task_id=? AND agent_id=?
		AND status='pending' AND kind='work' AND request=?
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=jobs.id)`,
		request, work.job, work.source, work.child, work.worker, raw.request)
	if err != nil {
		return nil, err
	}
	if n, err := update.RowsAffected(); err != nil || n != 1 {
		return nil, workItemPlanning("exact untouched worker request no longer permits revision")
	}
	return raw.request, nil
}
