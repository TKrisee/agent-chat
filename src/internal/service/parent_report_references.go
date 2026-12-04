package service

import (
	"database/sql"
	"path/filepath"

	"agentchat/src/internal/runtimeapi"
)

// A child acceptance and its parent wake commit together. The wake may include
// the exact review being applied after its accepted report has been recorded.
// Once committed, references are accepted only from a clean completed review.
const acceptedChildReports = `WITH accepted_child_reports AS (
	SELECT child.id AS child_id, child.project_id, review.agent_id AS po_id,
		report.id AS report_id, report.seq AS report_seq, review.kind, review.source_id
	FROM (SELECT parent_task_id,child_task_id FROM po_work_items
		UNION SELECT prior_parent_id,child_task_id FROM (` + acceptedPlanSupersessions + `)) item
	JOIN tasks parent ON parent.id=item.parent_task_id
	JOIN projects p ON p.id=parent.project_id AND p.po_id=parent.owner_id
	JOIN tasks child ON child.id=item.child_task_id AND child.project_id=p.id AND child.status='completed' AND child.owner_id=p.po_id
	JOIN accepted_task_reports accepted ON accepted.task_id=child.id
	JOIN jobs review ON review.id=accepted.job_id AND review.task_id=child.id AND review.project_id=p.id AND review.agent_id=p.po_id
	JOIN messages report ON report.id=accepted.message_id AND report.task_id=child.id AND report.project_id=p.id
		AND report.sender=review.agent_id AND report.recipient=review.agent_id AND report.role='po'
	WHERE review.agent_id=? AND report.room_id=? AND parent.id=? AND p.id=?
		AND COALESCE(review.diagnostic,'')=''
		AND (review.status='completed' OR (review.id=? AND review.status IN ('pending','submitted','running')))
		AND NOT EXISTS (SELECT 1 FROM project_team_retired r WHERE
			(r.kind='task' AND r.id IN (parent.id,child.id)) OR
			(r.kind='agent' AND r.id=p.po_id) OR (r.kind='job' AND r.id=review.id))
)`

const acceptedChildReportEvidence = acceptedChildReports + `, child_report_evidence AS (
	SELECT report_id AS message_id FROM accepted_child_reports
	UNION
	SELECT receipt.id FROM accepted_child_reports r
	JOIN messages receipt ON receipt.task_id=r.child_id AND receipt.project_id=r.project_id
		AND receipt.recipient=r.po_id AND receipt.role='worker' AND receipt.seq<r.report_seq
		AND receipt.room_id='dm:'||CASE WHEN receipt.sender<receipt.recipient
			THEN receipt.sender||':'||receipt.recipient ELSE receipt.recipient||':'||receipt.sender END
	JOIN agents worker ON worker.id=receipt.sender AND worker.project_id=r.project_id AND worker.role='worker'
	JOIN jobs work ON work.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=r.child_id
		AND latest.project_id=r.project_id AND latest.kind='work' ORDER BY latest.rowid DESC LIMIT 1)
		AND work.agent_id=worker.id AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
	JOIN messages assignment ON assignment.id=work.source_id AND assignment.task_id=r.child_id
		AND assignment.project_id=r.project_id AND assignment.seq<receipt.seq
	WHERE ((r.kind='review' AND r.source_id=receipt.id)
		OR (r.kind='po_followup' AND EXISTS (SELECT 1 FROM po_followups f WHERE f.source_id=r.source_id AND f.review_id=receipt.id))
		OR (r.kind='approval_approved' AND EXISTS (SELECT 1 FROM messages decision WHERE decision.id=r.source_id
			AND decision.task_id=r.child_id AND decision.project_id=r.project_id AND decision.sender='operator'
			AND decision.recipient=r.po_id AND decision.role='operator' AND decision.seq>receipt.seq)))
		AND receipt.id=(SELECT latest.id FROM messages latest JOIN agents a ON a.id=latest.sender
			AND a.project_id=r.project_id AND a.role='worker' WHERE latest.task_id=r.child_id AND latest.project_id=r.project_id
			AND latest.recipient=r.po_id AND latest.role='worker' AND latest.seq<r.report_seq ORDER BY latest.seq DESC LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM project_team_retired x WHERE
			(x.kind='agent' AND x.id=worker.id) OR (x.kind='job' AND x.id=work.id))
)`

const acceptedChildReportContextQuery = ` UNION SELECT * FROM (` + acceptedChildReportEvidence + `
	SELECT m.id,m.sender,m.role,m.text,m.seq,'' AS group_recipient,m.recipient,m.room_id
	FROM child_report_evidence evidence JOIN messages m ON m.id=evidence.message_id
	WHERE EXISTS (SELECT 1 FROM message_attachments links WHERE links.message_id=m.id)
	AND (m.role<>'po' OR EXISTS (
		SELECT 1 FROM message_attachments report_link
		WHERE report_link.message_id=m.id AND NOT EXISTS (
			SELECT 1 FROM child_report_evidence worker_evidence
			JOIN messages worker ON worker.id=worker_evidence.message_id
			JOIN message_attachments worker_link ON worker_link.message_id=worker.id
			WHERE worker.task_id=m.task_id AND worker.role='worker'
				AND worker_link.attachment_id=report_link.attachment_id
		)
	))
	ORDER BY m.seq DESC LIMIT 24)`

// Accepted references already travel with the report through attachment_shares.
// Treat a matching nomination as a reference, never as an uploaded file.
func (s *Service) parentReportStoredAttachments(db attachmentQuerier, j job, result runtimeapi.Result) (map[runtimeapi.Attachment]struct{}, error) {
	singleReport := len(result.Actions) == 1 && result.Actions[0].Type == "report"
	if j.Request.Role != "po" || j.Kind != "po_followup" || (!singleReport && !hasPOReportDecision(result)) {
		return nil, nil
	}
	rows, err := db.Query(acceptedChildReportEvidence+`
		SELECT evidence.message_id,a.id,a.name,a.media_type FROM child_report_evidence evidence
		JOIN message_attachments links ON links.message_id=evidence.message_id
		JOIN attachments a ON a.id=links.attachment_id`, j.Agent, directRoom(j.Agent, j.Agent), j.Task, j.Project, "")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	allowed := make(map[runtimeapi.Attachment]struct{})
	for rows.Next() {
		var messageID string
		var ref runtimeapi.AttachmentRef
		if err := rows.Scan(&messageID, &ref.ID, &ref.Name, &ref.MediaType); err != nil {
			return nil, err
		}
		ref.Path = filepath.Join(s.dir, "attachments", ref.ID)
		for _, message := range j.Request.Context {
			if message.ID != messageID {
				continue
			}
			for _, input := range message.Attachments {
				input.InlineText = nil
				if input == ref {
					allowed[runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType}] = struct{}{}
				}
			}
		}
	}
	return allowed, rows.Err()
}

// A child report and the reviewed receipt can both reference the same immutable
// attachment. Offer it once in the parent context while retaining both stored links.
func deduplicateAcceptedChildAttachments(tx *sql.Tx, po, task, project, applying string, messages []runtimeapi.Message) error {
	seen := map[string]bool{}
	for i := range messages {
		if len(messages[i].Attachments) == 0 {
			continue
		}
		rows, err := tx.Query(acceptedChildReportEvidence+`
			SELECT links.attachment_id FROM child_report_evidence evidence
			JOIN message_attachments links ON links.message_id=evidence.message_id
			WHERE evidence.message_id=?`, po, directRoom(po, po), task, project, applying, messages[i].ID)
		if err != nil {
			return err
		}
		eligible := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			eligible[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		refs := messages[i].Attachments[:0]
		for _, ref := range messages[i].Attachments {
			if eligible[ref.ID] {
				if seen[ref.ID] {
					continue
				}
				seen[ref.ID] = true
			}
			refs = append(refs, ref)
		}
		messages[i].Attachments = refs
	}
	return nil
}
