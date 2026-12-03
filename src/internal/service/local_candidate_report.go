package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// publishAcceptedLocalCandidate rolls up one exact new candidate review. The
// previous assignment and all input evidence remain private and unchanged.
func (s *Service) publishAcceptedLocalCandidate(tx *sql.Tx, review job) error {
	if review.Kind != "review" || !review.Request.IndependentReviewIsolation {
		return nil
	}
	var origin, parent, childReport, body string
	err := tx.QueryRow(`SELECT grant.origin_id,m.task_id,accepted.message_id,out.text
		FROM local_candidate_intents grant
		JOIN isolated_direct_assignments m ON m.job_id=grant.assignment_job_id
		 AND m.uncertain_job_id=grant.uncertain_job_id AND m.project_id=grant.project_id AND m.po_id=grant.po_id
		JOIN tasks parent ON parent.id=m.task_id AND parent.project_id=grant.project_id AND parent.owner_id=grant.po_id AND parent.status='assigned'
		JOIN jobs work ON work.id=grant.worker_job_id AND work.project_id=grant.project_id AND work.kind='work'
		 AND work.status='completed' AND COALESCE(work.diagnostic,'')='' AND work.result IS NOT NULL
		JOIN po_work_items i ON i.child_task_id=work.task_id AND i.parent_task_id=parent.id
		JOIN independent_review_workspaces custody ON custody.work_job_id=work.id
		 AND custody.uncertain_job_id=grant.uncertain_job_id AND custody.uncertain_workspace_path=m.old_workspace_path AND custody.blocked=0
		JOIN jobs r ON r.id=custody.job_id AND r.task_id=work.task_id AND r.agent_id=grant.po_id AND r.project_id=grant.project_id
		 AND r.status='completed' AND COALESCE(r.diagnostic,'')='' AND r.kind='review'
		JOIN messages receipt ON receipt.id=r.source_id AND receipt.sender=work.agent_id
		 AND receipt.recipient=grant.po_id AND receipt.role='worker' AND receipt.project_id=grant.project_id AND receipt.task_id=work.task_id
		JOIN accepted_task_reports accepted ON accepted.task_id=work.task_id AND accepted.job_id=r.id
		JOIN messages out ON out.id=accepted.message_id AND out.task_id=work.task_id AND out.project_id=grant.project_id
		 AND out.sender=grant.po_id AND out.recipient=grant.po_id AND out.role='po'
		WHERE r.id=? AND r.source_id=? AND r.task_id=? AND grant.project_id=? AND grant.po_id=?
		 AND (SELECT count(*) FROM po_work_items x WHERE x.parent_task_id=parent.id)=1
		 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (parent.id,r.task_id) AND h.status='active')
		 AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (parent.id,r.task_id) AND a.status='pending')
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id IN (r.task_id,parent.id))
		  OR (x.kind='job' AND x.id IN (work.id,r.id,grant.assignment_job_id))
		  OR (x.kind='agent' AND x.id IN (work.agent_id,grant.po_id)))`,
		review.ID, review.Source, review.Task, review.Project, review.Agent).Scan(&origin, &parent, &childReport, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	intent, err := readLocalCandidateIntent(tx, origin)
	if err != nil {
		return err
	}
	current, err := localCandidateIntentCurrent(tx, intent)
	if err != nil || !current {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return nil
	}
	po, err := getAgent(tx, review.Agent)
	if err != nil {
		return err
	}
	scope := review
	scope.Task = parent
	if err = moveTask(tx, scope, "assigned", "completed", review.Agent, review.Agent); err != nil {
		return err
	}
	var hasOutput bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM attachments file
		JOIN message_attachments link ON link.message_id=? AND link.attachment_id=file.id
		WHERE file.message_id=?)`, childReport, review.Source).Scan(&hasOutput); err != nil {
		return err
	}
	text := fmt.Sprintf("The project owner accepted the result of the scoped local candidate review. This receipt does not approve release, publication, or integration into a canonical workspace. Accepted child report %s:\n\n%s", childReport, body)
	if !hasOutput {
		text = localCandidateNoFileReport(childReport, body)
	}
	report, err := recordAcceptedTaskReport(tx, po, scope, root, text, nil)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
		SELECT ?,file.id FROM attachments file JOIN message_attachments link ON link.message_id=? AND link.attachment_id=file.id
		WHERE file.message_id=?`, report, childReport, review.Source); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	event, err := localCandidatePublicationEvent(tx, report, text)
	if err != nil {
		return err
	}
	return s.enqueue(tx, manager, review.Project, parent, report, "project_report", event)
}

func localCandidatePublicationEvent(tx *sql.Tx, report, text string) (string, error) {
	// Native publication consumes the exact event body and intentionally omits
	// general conversation context.
	names, err := querySlice(tx, `SELECT a.name FROM message_attachments link
		JOIN attachments a ON a.id=link.attachment_id WHERE link.message_id=? ORDER BY a.rowid`,
		func(row *sql.Rows) (string, error) {
			var name string
			err := row.Scan(&name)
			return snapshotQuote(name, 180), err
		}, report)
	if err != nil {
		return "", err
	}
	if len(names) != 0 {
		text += "\n\nFiles attached to the operator update: " + strings.Join(names, ", ") + "."
	}
	return text, nil
}

// A completed review can truthfully document a failure or blocked attempt.
// A Root summary must not turn a text-only receipt into a delivered build.
func localCandidateNoFileReport(report, body string) string {
	return fmt.Sprintf("No candidate files were delivered. The project owner recorded this outcome in report %s:\n\n%s", report, body)
}

func localCandidateReportWithoutFiles(tx *sql.Tx, relay job) (string, bool, error) {
	var report, body, issue string
	err := tx.QueryRow(`SELECT accepted.message_id,child.text FROM local_candidate_intents intent
		JOIN jobs assignment ON assignment.id=intent.assignment_job_id AND assignment.task_id=?
		JOIN jobs work ON work.id=intent.worker_job_id
		JOIN po_work_items item ON item.child_task_id=work.task_id AND item.parent_task_id=assignment.task_id
		JOIN accepted_task_reports accepted ON accepted.task_id=work.task_id
		JOIN accepted_task_reports parent ON parent.task_id=assignment.task_id AND parent.message_id=? AND parent.job_id=accepted.job_id
		JOIN messages child ON child.id=accepted.message_id AND child.sender=intent.po_id AND child.recipient=intent.po_id
		 AND child.role='po' AND child.task_id=work.task_id AND child.project_id=intent.project_id
		WHERE intent.project_id=? AND NOT EXISTS(SELECT 1 FROM message_attachments file WHERE file.message_id=parent.message_id)`,
		relay.Task, relay.Source, relay.Project).Scan(&report, &body)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`SELECT accepted.message_id, child.text,row.issue_id FROM local_candidate_issue_rows row
		 JOIN local_candidate_intents intent ON intent.origin_id=row.origin_id
		 JOIN jobs work ON work.id=row.worker_job_id AND work.task_id=?
		 JOIN accepted_task_reports accepted ON accepted.task_id=work.task_id
		 JOIN messages child ON child.id=accepted.message_id AND child.sender=intent.po_id AND child.recipient=intent.po_id
		 WHERE row.published_id=? AND intent.project_id=? AND row.disposition='reviewed'
		  AND NOT EXISTS(SELECT 1 FROM message_attachments file WHERE file.message_id=row.published_id)`,
			relay.Task, relay.Source, relay.Project).Scan(&report, &body, &issue)
	}

	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if issue != "" {
		return issue + " local result. " + localCandidateNoFileReport(report, body), true, nil
	}
	return localCandidateNoFileReport(report, body), true, nil
}
