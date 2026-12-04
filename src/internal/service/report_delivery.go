package service

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const reportDeliverySchema = `
CREATE TABLE IF NOT EXISTS accepted_task_reports (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id),
 message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS project_report_deliveries (
 relay_job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 message_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS backlog_milestone_publications (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 child_report_id TEXT NOT NULL UNIQUE REFERENCES accepted_task_reports(message_id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 worker_receipt_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 parent_id TEXT NOT NULL REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS project_report_decisions (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 report_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 decision_message_id TEXT UNIQUE REFERENCES messages(id),
 owner_message_id TEXT UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS project_report_choices (
 report_message_id TEXT PRIMARY KEY REFERENCES messages(id),
 card_message_id TEXT NOT NULL UNIQUE REFERENCES product_choice_cards(origin_id),
 owner_message_id TEXT UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS historical_report_choice_labels (
 card_message_id TEXT PRIMARY KEY REFERENCES messages(id),
 approval_id TEXT NOT NULL UNIQUE REFERENCES approvals(id),
 decision_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 option_a TEXT NOT NULL,
 option_b TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS state_historical_report_choice_labels_insert
AFTER INSERT ON historical_report_choice_labels BEGIN
 INSERT INTO state_feed(kind,entity) VALUES('message',NEW.card_message_id)
 ON CONFLICT(kind,entity) DO UPDATE SET version=excluded.version;
END;
CREATE TABLE IF NOT EXISTS detached_root_decision_receipts (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 decision_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS legacy_report_decision_links (
 approval_id TEXT PRIMARY KEY REFERENCES project_report_decisions(approval_id),
 root_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 operator_source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 report_delivery_id TEXT NOT NULL UNIQUE REFERENCES project_report_deliveries(message_id)
);
CREATE TABLE IF NOT EXISTS project_report_delivery_issues (
 relay_job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 notice_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS project_report_review_attempts (
 request_message_id TEXT PRIMARY KEY REFERENCES messages(id),
 relay_job_id TEXT NOT NULL REFERENCES project_report_delivery_issues(relay_job_id)
);
CREATE INDEX IF NOT EXISTS project_report_review_attempts_relay ON project_report_review_attempts(relay_job_id);
CREATE INDEX IF NOT EXISTS project_report_failed_relays ON jobs(agent_id,kind,status)
 WHERE kind='project_report' AND (status='uncertain' OR (status='completed' AND COALESCE(diagnostic,'')<>''));
`

func recordAcceptedTaskReport(tx *sql.Tx, po agent, j job, recipient, text string, files []attachmentData) (string, error) {
	id, err := outputMessage(tx, po, recipient, j, text, files)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(`INSERT INTO accepted_task_reports(task_id,message_id,job_id) VALUES(?,?,?)`, j.Task, id, j.ID)
	return id, err
}

func shareAcceptedChildReportAttachments(tx *sql.Tx, j job, po, report string) error {
	_, err := tx.Exec(acceptedChildReportEvidence+`
	 INSERT INTO attachment_shares(message_id,attachment_id)
	 SELECT ?,links.attachment_id FROM child_report_evidence evidence
	 JOIN message_attachments links ON links.message_id=evidence.message_id
	 ON CONFLICT(message_id,attachment_id) DO NOTHING`, po, directRoom(po, po), j.Task, j.Project, "", report)
	return err
}

func validateReportDecision(j job, result runtimeapi.Result, files []attachmentData) error {
	if len(result.Actions) == 0 {
		return nil
	}
	if len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 {
		return fmt.Errorf("%w: a project report can ask one standalone operator decision", errWorkflow)
	}
	action := result.Actions[0]
	if action.Type == runtimeapi.RequestProductChoiceAction {
		if !runtimeapi.ProjectReportChoiceShape(action, j.Project) || len(action.Title) > 160 ||
			len(action.Body) > 8192 || strings.ContainsAny(action.Title, "\r\n\x00") {
			return workItemPlanning("a report choice requires a single informational selection in the exact report scope")
		}
		return validateProductChoice(action.ProductChoice)
	}
	return validateReportDecisionAction(j.Project, action)
}

func validateReportDecisionAction(project string, action runtimeapi.Action) error {
	want := runtimeapi.Action{Type: "request_approval", Project: action.Project, Title: action.Title, Body: action.Body}
	if !reflect.DeepEqual(action, want) || (action.Project != "" && action.Project != project) ||
		strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" {
		return fmt.Errorf("%w: a project report decision must use the exact report scope and a specific question", errWorkflow)
	}
	return nil
}

func (s *Service) relayProjectReport(tx *sql.Tx, a agent, j job, text string, files []attachmentData) error {
	if err := verifyProjectReportSource(tx, j); err != nil {
		return err
	}
	if outcome, noFiles, err := localCandidateReportWithoutFiles(tx, j); err != nil {
		return err
	} else if noFiles {
		text, files = outcome, nil
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: report relay requires an operator-facing summary", errWorkflow)
	}
	id, err := outputMessage(tx, a, operator, j, text, files)
	if err != nil {
		return err
	}
	if err := shareTaskAttachments(tx, j.Source, id); err != nil {
		return err
	}
	return recordProjectReportDelivery(tx, j.ID, id)
}

func verifyProjectReportSource(tx *sql.Tx, j job) error {
	milestone, err := backlogMilestonePublication(tx, j.Source)
	if err != nil {
		return err
	}
	if milestone {
		current, err := backlogMilestoneSourceCurrent(tx, j)
		if err != nil {
			return err
		}
		if !current {
			return workItemPlanning("the exact accepted backlog milestone is no longer available")
		}
	}
	var id string
	err = tx.QueryRow(`SELECT m.id FROM messages m JOIN projects p ON p.id=m.project_id
		JOIN tasks t ON t.id=m.task_id AND t.project_id=p.id AND t.status='completed' AND t.owner_id=p.po_id
		JOIN agents owner ON owner.id=p.po_id AND owner.project_id=p.id AND owner.role='po'
		WHERE m.id=? AND m.task_id=? AND p.id=? AND m.sender=owner.id AND m.recipient=? AND m.role='po'
		AND m.room_id='dm:'||CASE WHEN m.sender<m.recipient THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END
		AND length(trim(m.text))>0
		AND (? OR NOT EXISTS(SELECT 1 FROM accepted_task_reports r WHERE r.task_id=t.id AND r.message_id<>m.id)
		 OR EXISTS(SELECT 1 FROM local_candidate_issue_rows row JOIN jobs work ON work.id=row.worker_job_id
			JOIN local_candidate_intents intent ON intent.origin_id=row.origin_id AND intent.project_id=p.id AND intent.po_id=owner.id
			WHERE row.published_id=m.id AND row.disposition='reviewed' AND work.task_id=t.id))`, j.Source, j.Task, j.Project, root, milestone).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: exact accepted PO report unavailable", errWorkflow)
	}
	return err
}

func recordProjectReportDelivery(tx *sql.Tx, relay, message string) error {
	_, err := tx.Exec(`INSERT INTO project_report_deliveries(relay_job_id,message_id) VALUES(?,?)`, relay, message)
	return err
}

const projectReportRecovery = "project_report_recovery"

const reportRecoveryGuide = "Produce only an operator-facing summary of the exact accepted report supplied in context. Preserve the saved outcome and omit unrelated private material. Do not perform work, use tools, or repeat any prior effects. Return no orchestration actions and no new files. Nominate only exact linked report attachments that you have reviewed and explicitly authorize for this operator delivery."

func reportRelay(tx *sql.Tx, relayID string) (j job, err error) {
	err = tx.QueryRow(`SELECT id,project_id,task_id,source_id FROM jobs WHERE id=? AND agent_id=? AND kind='project_report' AND
	 (status='uncertain' OR (status='completed' AND COALESCE(diagnostic,'')<>'')) AND project_id IS NOT NULL AND task_id IS NOT NULL
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=jobs.id)`, relayID, root).
		Scan(&j.ID, &j.Project, &j.Task, &j.Source)
	return j, err
}

func recordProjectReportIssue(tx *sql.Tx, relayID string) error {
	j, err := reportRelay(tx, relayID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := verifyProjectReportSource(tx, j); err != nil {
		if errors.Is(err, errWorkflow) {
			return nil
		}
		return err
	}
	var known int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_report_delivery_issues WHERE relay_job_id=? UNION ALL
		SELECT 1 FROM project_report_deliveries WHERE relay_job_id=?)`, relayID, relayID).Scan(&known); err != nil || known != 0 {
		return err
	}
	id := newID()
	const notice = "The project owner’s accepted report is saved, but Root’s relay did not complete. Reply to this message with /recover-report to request a fresh delivery review. The original attempt remains recorded."
	if err := addMessage(tx, id, root, operator, "system", notice, j.Project, j.Task); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO project_report_delivery_issues(relay_job_id,notice_id) VALUES(?,?)`, relayID, id)
	return err
}

func backfillProjectReportIssues(tx *sql.Tx) error {
	ids, err := querySlice(tx, `SELECT id FROM jobs j WHERE j.agent_id=? AND j.kind='project_report'
		AND (j.status='uncertain' OR (j.status='completed' AND COALESCE(j.diagnostic,'')<>''))
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=j.id)
		AND NOT EXISTS(SELECT 1 FROM project_report_delivery_issues x WHERE x.relay_job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM project_report_deliveries d WHERE d.relay_job_id=j.id)`, func(rows *sql.Rows) (string, error) {
		var id string
		err := rows.Scan(&id)
		return id, err
	}, root)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := recordProjectReportIssue(tx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) requestProjectReportRecovery(tx *sql.Tx, request, notice string) error {
	var relay string
	err := tx.QueryRow(`SELECT i.relay_job_id FROM project_report_delivery_issues i
		JOIN messages n ON n.id=i.notice_id AND n.sender=? AND n.recipient=? AND n.role='system' AND n.room_id=?
		WHERE i.notice_id=?`, root, operator, directRoom(root, operator), notice).Scan(&relay)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: reply to the exact report delivery notice", errInvalid)
	}
	if err != nil {
		return err
	}
	j, err := reportRelay(tx, relay)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: pending report delivery is unavailable", errConflict)
	}
	if err != nil {
		return err
	}
	if err := verifyProjectReportSource(tx, j); err != nil {
		return err
	}
	var busy int
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_report_deliveries d WHERE d.relay_job_id=? UNION ALL
		SELECT 1 FROM project_report_review_attempts r JOIN jobs j ON j.source_id=r.request_message_id
		WHERE r.relay_job_id=? AND j.kind=? AND j.status IN ('pending','submitted','running','uncertain'))`, relay, relay, projectReportRecovery).Scan(&busy)
	if err != nil {
		return err
	}
	if busy != 0 {
		return fmt.Errorf("%w: report recovery is queued, unresolved, or already delivered", errConflict)
	}
	if _, err := tx.Exec(`INSERT INTO project_report_review_attempts(request_message_id,relay_job_id) VALUES(?,?)`, request, relay); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.enqueue(tx, manager, j.Project, j.Task, request, projectReportRecovery, reportRecoveryGuide)
}

func (s *Service) relayRecoveredProjectReport(tx *sql.Tx, a agent, j job, text string, refs []runtimeapi.Attachment) error {
	var relay, notice string
	err := tx.QueryRow(`SELECT r.relay_job_id,i.notice_id FROM project_report_review_attempts r
		JOIN project_report_delivery_issues i ON i.relay_job_id=r.relay_job_id
		JOIN message_replies reply ON reply.message_id=r.request_message_id AND reply.parent_id=i.notice_id
		JOIN messages m ON m.id=r.request_message_id AND m.sender=? AND m.recipient=? AND m.role='operator' AND m.room_id=? AND m.text='/recover-report'
		WHERE r.request_message_id=? AND NOT EXISTS(SELECT 1 FROM project_report_deliveries d WHERE d.relay_job_id=r.relay_job_id)`, operator, root, directRoom(root, operator), j.Source).Scan(&relay, &notice)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: exact report recovery unavailable", errWorkflow)
	}
	if err != nil {
		return err
	}
	original, err := reportRelay(tx, relay)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (original.Task != j.Task || original.Project != j.Project)) {
		return fmt.Errorf("%w: report recovery scope changed", errWorkflow)
	}
	if err != nil {
		return err
	}
	if err := verifyProjectReportSource(tx, original); err != nil {
		return err
	}
	if outcome, noFiles, err := localCandidateReportWithoutFiles(tx, original); err != nil {
		return err
	} else if noFiles {
		text, refs = outcome, nil
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: report recovery requires an operator-facing summary", errWorkflow)
	}
	id, err := outputMessage(tx, a, operator, j, text, nil)
	if err != nil {
		return err
	}
	if err := s.shareNominatedReportAttachments(tx, original.Source, id, refs); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, id, notice); err != nil {
		return err
	}
	return recordProjectReportDelivery(tx, relay, id)
}
