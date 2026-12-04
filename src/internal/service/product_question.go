package service

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const productAnswerInstructions = "Assess only the pinned product question and authenticated operator answer. Record the selected option, whether it fits the existing scope, and any remaining prerequisite. This answer never grants new work, access, spend, workspace reuse, approval release or authority to repeat effects. Return substantive text only for the existing project owner and Root. Do not use tools, dispatch work, return actions or attach files."

// The report is the immutable artifact of a completed direct-child review.
const productReceiptProvenance = `
 FROM accepted_task_reports a
 JOIN tasks child ON child.id=a.task_id AND child.status='completed'
 JOIN po_work_items i ON i.child_task_id=child.id
 JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=child.project_id AND parent.status IN ('assigned','blocked')
 JOIN projects p ON p.id=parent.project_id AND p.po_id=parent.owner_id AND p.po_id=child.owner_id
 JOIN direct_root_assignments d ON d.task_id=parent.id AND d.project_id=p.id AND d.po_id=p.po_id
 JOIN messages report ON report.id=a.message_id AND report.task_id=child.id AND report.project_id=p.id
	AND report.sender=p.po_id AND report.recipient=p.po_id AND report.role='po' AND report.room_id='dm:'||p.po_id||':'||p.po_id
 JOIN jobs review ON review.id=a.job_id AND review.task_id=child.id AND review.project_id=p.id AND review.agent_id=p.po_id
	AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
 JOIN messages receipt ON receipt.id=review.source_id AND receipt.task_id=child.id AND receipt.project_id=p.id
	AND receipt.recipient=p.po_id AND receipt.role='worker' AND receipt.seq<report.seq
 JOIN agents worker ON worker.id=receipt.sender AND worker.project_id=p.id AND worker.role='worker'
	 AND receipt.room_id='dm:'||CASE WHEN worker.id<p.po_id THEN worker.id||':'||p.po_id ELSE p.po_id||':'||worker.id END
 JOIN jobs work ON work.task_id=child.id AND work.project_id=p.id AND work.agent_id=receipt.sender AND work.kind='work'
	AND work.status='completed' AND COALESCE(work.diagnostic,'')='' AND work.result IS NOT NULL AND work.rowid<review.rowid
 JOIN messages input ON input.id=work.source_id AND input.task_id=child.id AND input.project_id=p.id AND input.seq<receipt.seq
 WHERE parent.id=? AND p.id=? AND p.po_id=?
	AND d.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')
	AND d.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')
	AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id IN (child.id,parent.id))
		OR (x.kind='agent' AND x.id IN (p.po_id,work.agent_id)) OR (x.kind='job' AND x.id IN (d.root_job_id,work.id,review.id)))
	AND (SELECT count(*) FROM jobs prior WHERE prior.task_id=child.id AND prior.kind='work')=1`

const productReceiptUnavailableReason = `CASE
	WHEN p.stopped<>0 THEN 'This project is stopped.'
	WHEN EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id IN (parent.id,child.id) AND h.status='active') THEN 'This question’s assignment or evidence is held.'
	WHEN parent.status<>'assigned' THEN 'This question’s assignment is blocked.'
	WHEN EXISTS(SELECT 1 FROM jobs u WHERE u.task_id=child.id AND u.status IN ('pending','submitted','running','uncertain')) THEN 'The work that supplied this question’s evidence is unsettled.'
	ELSE '' END`

const productReceiptLineage = productReceiptProvenance + " AND (" + productReceiptUnavailableReason + ")=''"

// This exception applies only to answering an already delivered question.
// It does not offer a new question, reopen a parent, or release either hold.
const productAnswerHeldParent = `(parent.status='blocked' AND
	(SELECT count(*) FROM task_holds h WHERE h.task_id=parent.id AND h.status='active')=1
	AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.task_id=parent.id AND u.status='uncertain')
	AND EXISTS(
		SELECT 1 FROM task_holds h
		JOIN jobs held ON held.id=h.job_id AND held.task_id=parent.id AND held.project_id=p.id
			AND held.agent_id=p.po_id AND held.status='completed' AND COALESCE(held.diagnostic,'')='' AND held.result IS NOT NULL
		JOIN messages hold_source ON hold_source.id=h.root_source_id AND hold_source.sender=p.po_id
			AND hold_source.recipient='root' AND hold_source.role='po' AND hold_source.task_id=parent.id
			AND hold_source.project_id=p.id
			AND hold_source.room_id='dm:'||CASE WHEN p.po_id<'root' THEN p.po_id||':root' ELSE 'root:'||p.po_id END
		JOIN po_product_questions q ON q.parent_id=parent.id AND q.report_id=a.message_id
		JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator'
			AND shown.role='root' AND shown.room_id='dm:operator:root' AND shown.task_id=parent.id
			AND shown.project_id=p.id AND shown.seq<hold_source.seq
		WHERE h.task_id=parent.id AND h.project_id=p.id AND h.po_id=p.po_id
			AND h.phase='assigned' AND h.assignment_id=d.assignment_id AND h.status='active'
			AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=held.id)))`

// A recorded PO stop can leave the task blocked without creating a hold.
// Only its read-only answer lane remains available.
const productAnswerCleanBlockedParent = `(parent.status='blocked'
 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=parent.id AND h.status='active')
 AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=parent.id AND ap.status='pending')
 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=p.po_id AND other.status='uncertain'
  AND NOT ` + localHoldReadOnlyJob + `)
 AND EXISTS(
  SELECT 1 FROM jobs paused
  JOIN po_followups f ON f.source_id=paused.source_id AND f.phase='assigned' AND f.assignment_id=d.assignment_id
  JOIN workflow_notices n ON n.event_key='blocked:'||paused.id AND n.project_id=p.id
  JOIN messages notice ON notice.id=n.message_id AND notice.project_id=p.id
   AND notice.sender='service' AND notice.role='system' AND notice.room_id='group:'||p.id
  JOIN po_product_questions q ON q.parent_id=parent.id AND q.report_id=a.message_id
  JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator'
   AND shown.role='root' AND shown.room_id='dm:operator:root' AND shown.task_id=parent.id
   AND shown.project_id=p.id AND shown.seq<notice.seq
  WHERE paused.task_id=parent.id AND paused.project_id=p.id AND paused.agent_id=p.po_id
   AND paused.kind='po_followup' AND paused.status='completed' AND COALESCE(paused.diagnostic,'')=''
   AND paused.result IS NOT NULL
   AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=paused.id)
   AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=parent.id AND later.rowid>paused.rowid
    AND ((later.agent_id=p.po_id AND later.kind<>'po_hold_answer_assessment')
     OR (later.agent_id='root' AND COALESCE(later.diagnostic,'')<>'')))
   AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.task_id=parent.id AND
    (u.status='uncertain' OR (u.status IN ('pending','submitted','running')
     AND u.id<>COALESCE(q.assessment_job_id,''))))))
`

const productAnswerUnavailableReason = `CASE
	WHEN p.stopped<>0 THEN 'This project is stopped.'
	WHEN EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=child.id AND h.status='active') THEN 'This question’s evidence is held.'
	WHEN (parent.status<>'assigned' OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=parent.id AND h.status='active'))
		AND NOT ` + productAnswerHeldParent + ` AND NOT ` + productAnswerCleanBlockedParent + ` THEN 'This question’s assignment is blocked.'
	WHEN EXISTS(SELECT 1 FROM jobs u WHERE u.task_id=child.id AND u.status IN ('pending','submitted','running','uncertain')) THEN 'The work that supplied this question’s evidence is unsettled.'
	ELSE '' END`

const productAnswerReceiptLineage = productReceiptProvenance + " AND (" + productAnswerUnavailableReason + ")=''"

type productReceipt struct{ report, source, review, title string }

func scanProductReceipt(r *sql.Rows) (productReceipt, error) {
	var v productReceipt
	err := r.Scan(&v.report, &v.source, &v.review, &v.title)
	return v, err
}

func productReceiptFor(tx *sql.Tx, parent, project, po, report string) (productReceipt, bool, error) {
	return lookupProductReceipt(tx, parent, project, po, report, productReceiptLineage)
}

func productAnswerReceiptFor(tx *sql.Tx, parent, project, po, report string) (productReceipt, bool, error) {
	return lookupProductReceipt(tx, parent, project, po, report, productAnswerReceiptLineage)
}

func lookupProductReceipt(tx *sql.Tx, parent, project, po, report, lineage string) (productReceipt, bool, error) {
	rows, err := querySlice(tx, `SELECT a.message_id,receipt.id,review.id,child.title`+lineage+
		` AND a.message_id=?`, scanProductReceipt, parent, project, po, report)
	if err != nil || len(rows) != 1 {
		return productReceipt{}, false, err
	}
	return rows[0], true, nil
}

func productQuestionOffer(tx *sql.Tx, j job) (string, error) {
	if !runtimeapi.ProductQuestionAllowed(j.Request) {
		return "", nil
	}
	reports, err := querySlice(tx, `SELECT a.message_id,receipt.id,review.id,child.title`+productReceiptLineage+
		` AND NOT EXISTS(SELECT 1 FROM po_product_questions q WHERE q.parent_id=parent.id AND q.report_id=a.message_id)
		  ORDER BY report.seq DESC LIMIT 8`, scanProductReceipt, j.Task, j.Project, j.Agent)
	if err != nil || len(reports) == 0 {
		return "", err
	}
	var b strings.Builder
	b.WriteString("\n\nFor a real informational product choice about an accepted result, request_product_question routes through Root. Set project, title, body, and reply_to to one offered accepted report. Include only exact eligible reference_ids needed by the operator. Leave other fields empty. You may include ordinary independent queue_work_item actions in this result; do not start dependent work before an assessed answer. This is not a request for new authority or execution approval.\n")
	for _, r := range reports {
		fmt.Fprintf(&b, "Accepted report %s: %s\n", r.report, snapshotQuote(r.title, 160))
		files, e := citedAcceptedReportFiles(tx, j, r.report)
		if e != nil {
			return "", e
		}
		for _, file := range files {
			ok, e := reviewedWorkerReferenceEligible(tx, file.id, j.Project, j.Agent, r.source, r.review)
			if e != nil {
				return "", e
			}
			if ok {
				fmt.Fprintf(&b, "  attachment %s name=%s type=%s\n", file.id, snapshotQuote(file.name, 160), snapshotQuote(file.media, 64))
			}
		}
	}
	return b.String(), nil
}

func productAttachmentEligible(tx *sql.Tx, file, project, po string, receipt productReceipt) (bool, error) {
	var linked bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM message_attachments link JOIN attachments a ON a.id=link.attachment_id
		WHERE link.message_id=? AND link.attachment_id=? AND length(a.content)<=?)`,
		receipt.report, file, maxAttachment).Scan(&linked)
	if err != nil || !linked {
		return false, err
	}
	return reviewedWorkerReferenceEligible(tx, file, project, po, receipt.source, receipt.review)
}

func (s *Service) requestProductQuestion(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if !runtimeapi.ProductQuestionAllowed(j.Request) || len(result.Actions) != 1 || len(result.Attachments) != 0 || len(files) != 0 {
		return workItemPlanning("a product question requires a current ordinary planning turn without uploaded files")
	}
	action := result.Actions[0]
	if !runtimeapi.ProductQuestionShape(action) || action.Project != j.Project || !clientID.MatchString(action.ReplyTo) {
		return workItemPlanning("a product question requires an exact accepted report, title and question")
	}
	if action.ProductChoice != nil {
		if err := validateProductChoice(action.ProductChoice); err != nil {
			return err
		}
	}
	allowed, err := projectPlanCurrent(tx, j)
	if err != nil {
		return err
	}
	receipt, eligible, err := productReceiptFor(tx, j.Task, j.Project, j.Agent, action.ReplyTo)
	if err != nil {
		return err
	}
	if !allowed || !eligible {
		return workItemPlanning("accepted product evidence is unavailable to this planning turn")
	}
	var dependentWork bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accepted_task_reports accepted
		JOIN po_work_items sibling ON sibling.parent_task_id=?
		JOIN jobs w ON w.task_id=sibling.child_task_id AND w.kind='work' AND w.status IN ('pending','submitted','running','uncertain')
		WHERE accepted.message_id=? AND (
			EXISTS(SELECT 1 FROM po_work_dependencies d WHERE d.child_task_id=w.task_id AND d.prerequisite_task_id=accepted.task_id)
			OR EXISTS(SELECT 1 FROM worker_reference_inputs ref JOIN message_attachments evidence
				ON evidence.attachment_id=ref.attachment_id AND evidence.message_id=accepted.message_id WHERE ref.source_id=w.source_id)
			OR EXISTS(SELECT 1 FROM project_tracked_issue_work scope JOIN project_tracked_issue_work other
				ON other.project_id=scope.project_id AND other.source=scope.source AND other.issue_id=scope.issue_id
				WHERE scope.child_task_id=accepted.task_id AND other.child_task_id=w.task_id)))`, j.Task, receipt.report).Scan(&dependentWork)
	if err != nil {
		return err
	}
	if dependentWork {
		return workItemPlanning("reconcile the existing dependent dispatch before asking this product question")
	}
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_product_questions WHERE parent_id=? AND report_id=?
	 UNION ALL SELECT 1 FROM accepted_report_feedback f JOIN jobs j ON j.id=f.review_job_id
	 WHERE f.report_id=? AND (f.question_id IS NOT NULL OR j.status<>'completed' OR COALESCE(j.diagnostic,'')=''))`,
		j.Task, receipt.report, receipt.report).Scan(&exists); err != nil || exists {
		return err
	}
	source := newID()
	title := strings.TrimSpace(action.Title)
	question := strings.TrimSpace(action.Body)
	if err = addMessage(tx, source, j.Agent, root, "po", title+"\n\n"+question, j.Project, j.Task); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range action.ReferenceIDs {
		if !clientID.MatchString(id) || seen[id] {
			return workItemPlanning("product question attachment IDs must be exact and distinct")
		}
		seen[id] = true
		ok, err := productAttachmentEligible(tx, id, j.Project, j.Agent, receipt)
		if err != nil {
			return err
		}
		if !ok {
			return workItemPlanning("product question attachment is not from the exact reviewed receipt")
		}

		if _, err = tx.Exec("INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)", source, id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("INSERT INTO po_product_questions(po_message_id,parent_id,report_id) VALUES(?,?,?)", source, j.Task, receipt.report); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO po_product_question_origins(question_id,job_id) VALUES(?,?)", source, j.ID); err != nil {
		return err
	}
	if action.ProductChoice != nil {
		if err = persistProductChoice(tx, source, "", action.ProductChoice); err != nil {
			return err
		}
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	instructions := "Forward this exact product question only."
	if action.ProductChoice != nil {
		instructions += " Agent Chat displays the recorded option labels separately. Keep the question and necessary context in body, without repeating or rewriting the option list."
	}
	return s.enqueue(tx, manager, j.Project, "", source, runtimeapi.RootWorkerQuestionKind, instructions)
}

func (s *Service) forwardProductQuestion(tx *sql.Tx, j job, a runtimeapi.Action) (bool, error) {
	var parent, report, po, project, text, delivered string
	err := tx.QueryRow(`SELECT q.parent_id,q.report_id,m.sender,m.project_id,m.text,COALESCE(q.root_message_id,'')
		FROM po_product_questions q JOIN messages m ON m.id=q.po_message_id WHERE q.po_message_id=?`, j.Source).
		Scan(&parent, &report, &po, &project, &text, &delivered)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if j.Agent != root || a.Project != project || j.Project != project || a.ReplyTo != j.Source || len(a.Body) > 8192 {
		return true, errWorkflow
	}
	if delivered != "" {
		return true, nil
	}
	receipt, ok, err := productReceiptFor(tx, parent, project, po, report)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, workItemPlanning("product question receipt is no longer current")
	}
	ids, err := querySlice(tx, "SELECT attachment_id FROM attachment_shares WHERE message_id=?", func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, j.Source)
	if err != nil {
		return true, err
	}
	for _, id := range ids {
		ok, err := productAttachmentEligible(tx, id, project, po, receipt)
		if err != nil {
			return true, err
		}
		if !ok {
			return true, workItemPlanning("product question attachment authority changed")
		}
	}
	id := newID()
	// The operator sees Root's question. Keep the original in the protected
	// PO message, which remains bound to the exact receipt and reply route.
	body := strings.TrimSpace(a.Body)
	if body == "" {
		body = text
	}
	if err = addMessage(tx, id, root, operator, "root", body, project, parent); err != nil {
		return true, err
	}
	if err = shareTaskAttachments(tx, j.Source, id); err != nil {
		return true, err
	}
	if _, err = tx.Exec("UPDATE product_choice_cards SET message_id=? WHERE origin_id=? AND message_id IS NULL", id, j.Source); err != nil {
		return true, err
	}
	_, err = tx.Exec("UPDATE po_product_questions SET root_message_id=? WHERE po_message_id=? AND root_message_id IS NULL", id, j.Source)
	return true, err
}

func (s *Service) routeProductQuestionAnswer(tx *sql.Tx, id, quoted string, hasExtra bool) (bool, bool, error) {
	var incompatible bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM product_choice_cards WHERE message_id=? AND COALESCE(answer_id,'')<>?)", quoted, id).Scan(&incompatible); err != nil {
		return false, false, err
	}
	if incompatible {
		return true, false, fmt.Errorf("%w: select an offered option on this product question", errConflict)
	}
	var source, parent, report, po, project, text, answer, prior string
	err := tx.QueryRow(`SELECT q.po_message_id,q.parent_id,q.report_id,m.sender,m.project_id,m.text,a.text,COALESCE(q.answer_id,'')
		FROM po_product_questions q JOIN messages m ON m.id=q.po_message_id AND m.role='po' AND m.recipient='root'
		    AND m.task_id=q.parent_id AND m.room_id='dm:'||CASE WHEN m.sender<'root' THEN m.sender||':root' ELSE 'root:'||m.sender END
		JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator' AND shown.room_id='dm:operator:root'
		 AND shown.role='root' AND shown.task_id=q.parent_id AND shown.project_id=m.project_id
		JOIN message_replies edge ON edge.parent_id=shown.id AND edge.message_id=?
		JOIN messages a ON a.id=edge.message_id AND a.sender='operator' AND a.recipient='root' AND a.role='operator' AND a.room_id=shown.room_id AND a.seq>shown.seq
		WHERE q.root_message_id=?`, id, quoted).Scan(&source, &parent, &report, &po, &project, &text, &answer, &prior)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if prior != "" {
		return true, false, operatorRootNotice(tx, project, parent, "The original answer to this product question is already recorded. This reply did not grant work or change the scoped assessment.")
	}
	if hasExtra {
		return true, false, operatorRootNotice(tx, project, parent, "This product question accepts a quoted text answer. Attachments or additional grants were not applied to the question.")
	}
	var exactReplies int
	err = tx.QueryRow(`SELECT count(*) FROM message_replies edge
		JOIN messages shown ON shown.id=edge.parent_id
		JOIN messages reply ON reply.id=edge.message_id AND reply.sender='operator' AND reply.recipient='root'
		 AND reply.role='operator' AND reply.room_id=shown.room_id AND reply.seq>shown.seq
		WHERE edge.parent_id=?`, quoted).Scan(&exactReplies)
	if err != nil {
		return true, false, err
	}
	if exactReplies != 1 {
		return true, false, fmt.Errorf("%w: this product question already has a quoted reply; no new answer was recorded", errConflict)
	}
	_, ok, err := productAnswerReceiptFor(tx, parent, project, po, report)
	if err != nil {
		return true, false, err
	}
	if !ok {
		return true, false, fmt.Errorf("%w: this product question cannot accept an answer while its assignment or evidence is unavailable", errConflict)
	}
	msg := newID()
	context := fmt.Sprintf("Exact PO product question %s, sent by Root as %s, about accepted result %s:\n%s\n\nAuthenticated operator answer %s (quoted):\n%s", source, quoted, report, text, id, answer)
	if err = addMessage(tx, msg, "service", po, "system", context, project, parent); err != nil {
		return true, false, err
	}
	refs, err := s.productAnswerEvidence(tx, quoted, report, project, po, parent)
	if err != nil {
		return true, false, err
	}
	for _, ref := range refs {
		if _, err = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, msg, ref.ID); err != nil {
			return true, false, err
		}
	}
	jobID, err := s.insertLocalHoldAnswerAssessmentWithEvidence(tx, msg, po, project, parent, context, refs, productAnswerInstructions)
	if err != nil {
		return true, false, err
	}
	_, err = tx.Exec("UPDATE po_product_questions SET answer_id=?,assessment_job_id=? WHERE po_message_id=? AND answer_id IS NULL", id, jobID, source)
	return true, err == nil, err
}

func (s *Service) productQuestionAssessmentCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	var parent, report, po, project, shown string
	err := tx.QueryRow(`SELECT q.parent_id,q.report_id,m.sender,m.project_id,q.root_message_id
		FROM po_product_questions q JOIN messages m ON m.id=q.po_message_id WHERE q.assessment_job_id=? AND q.assessment_id IS NULL`,
		j.ID).Scan(&parent, &report, &po, &project, &shown)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if parent != j.Task || po != j.Agent || project != j.Project || j.Request.Instructions != productAnswerInstructions || len(j.Request.Context) != 1 {
		return true, false, nil
	}
	_, ok, err := productAnswerReceiptFor(tx, parent, project, po, report)
	if err != nil || !ok {
		return true, false, err
	}
	var text string
	err = tx.QueryRow(`SELECT text FROM messages WHERE id=? AND sender='service' AND recipient=? AND role='system'
		AND room_id=? AND task_id=? AND project_id=?`, j.Source, po, directRoom("service", po), parent, project).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	m := j.Request.Context[0]
	refs, err := s.productAnswerEvidence(tx, shown, report, project, po, parent)
	if err != nil {
		return true, false, err
	}
	fenced, err := localHoldAnswerAssessmentFenced(tx, po)
	evidenceCurrent := (!j.Request.ProductAnswerEvidence && len(m.Attachments) == 0) ||
		(j.Request.ProductAnswerEvidence && len(refs) > 0 && reflect.DeepEqual(m.Attachments, refs))
	return true, !fenced && m.ID == j.Source && m.Sender == "service" && m.Role == "system" && m.Text == text && evidenceCurrent && m.GroupRecipient == "", err
}

// Reuse only images that were actually presented on the exact question, and
// recheck the same reviewed receipt authority at admission and consumption.
func (s *Service) productAnswerEvidence(tx *sql.Tx, shown, report, project, po, parent string) ([]runtimeapi.AttachmentRef, error) {
	receipt, ok, err := productAnswerReceiptFor(tx, parent, project, po, report)
	if err != nil || !ok {
		return nil, err
	}
	files, err := querySlice(tx, `SELECT a.id,a.name,a.media_type,length(a.content),substr(a.content,1,512) FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id WHERE l.message_id=? ORDER BY a.id`, func(r *sql.Rows) (rootEvidenceFile, error) {
		var f rootEvidenceFile
		var header []byte
		err := r.Scan(&f.ref.ID, &f.ref.Name, &f.ref.MediaType, &f.size, &header)
		f.extension = evidenceImageExtension(header)
		return f, err
	}, shown)
	if err != nil {
		return nil, err
	}
	var refs []runtimeapi.AttachmentRef
	var budget evidenceBudget
	for _, f := range files {
		if f.extension == "" {
			continue
		}
		allowed, e := productAttachmentEligible(tx, f.ref.ID, project, po, receipt)
		if e != nil {
			return nil, e
		}
		if !allowed {
			return nil, errWorkflow
		}
		budget.add(f.size, true)
		if !budget.fits() {
			return nil, errWorkflow
		}
		f.ref.Path = filepath.Join(s.dir, "attachments", f.ref.ID+f.extension)
		refs = append(refs, f.ref)
	}
	return refs, nil
}

func recordProductQuestionAssessment(tx *sql.Tx, j job, text string) (bool, error) {
	var source string
	err := tx.QueryRow("SELECT po_message_id FROM po_product_questions WHERE assessment_job_id=? AND assessment_id IS NULL", j.ID).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	output := newID()
	if err = addMessage(tx, output, j.Agent, root, "po", text, j.Project, j.Task); err != nil {
		return true, err
	}
	if _, err = tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", output, source); err != nil {
		return true, err
	}
	if _, err = tx.Exec("INSERT INTO po_progress_notes(message_id) VALUES(?)", output); err != nil {
		return true, err
	}
	if _, err = tx.Exec("UPDATE po_product_questions SET assessment_id=? WHERE po_message_id=? AND assessment_id IS NULL", output, source); err != nil {
		return true, err
	}
	return true, operatorRootNotice(tx, j.Project, j.Task, "The project owner assessed your exact product answer. Existing work authority and other gates still apply.")

}

func guardPendingProductDependency(tx *sql.Tx, parent string, action runtimeapi.Action, prerequisites []string, independentReport ...string) error {
	rows, err := querySlice(tx, `SELECT a.task_id,a.message_id,COALESCE(t.source,''),COALESCE(t.issue_id,'')
		FROM po_product_questions q JOIN accepted_task_reports a ON a.message_id=q.report_id
		LEFT JOIN project_tracked_issue_work t ON t.child_task_id=a.task_id
		WHERE q.parent_id=? AND q.assessment_id IS NULL`, func(r *sql.Rows) ([4]string, error) {
		var v [4]string
		err := r.Scan(&v[0], &v[1], &v[2], &v[3])
		return v, err
	}, parent)
	if err != nil {
		return err
	}
	for _, v := range rows {
		if v[2] != "" && action.ExternalIssueSource == v[2] && action.ExternalIssueID == v[3] &&
			(len(independentReport) == 0 || independentReport[0] != v[1]) {
			return workItemPlanning("assess the product answer before dispatching work on its exact tracked issue")
		}
		for _, prerequisite := range prerequisites {
			if prerequisite == v[0] {
				return workItemPlanning("assess the product answer before dispatching its exact dependent work")
			}
		}
		for _, ref := range action.ReferenceIDs {
			var uses bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM message_attachments WHERE message_id=? AND attachment_id=?)", v[1], ref).Scan(&uses); err != nil {
				return err
			}
			if uses {
				return workItemPlanning("assess the product answer before dispatching work with its exact reviewed artifact")
			}
		}
	}
	return nil
}

// A delivered product question can explain a passive, child-free planning
// turn. It never exempts a correction, hold, or pending protected approval.
func waitingForProductQuestion(tx *sql.Tx, j job) (bool, error) {
	reports, err := querySlice(tx, `SELECT q.report_id FROM po_product_questions q
		JOIN messages original ON original.id=q.po_message_id AND original.sender=? AND original.recipient='root'
			AND original.role='po' AND original.project_id=? AND original.task_id=q.parent_id
		LEFT JOIN messages shown ON shown.id=q.root_message_id AND shown.sender='root' AND shown.recipient='operator'
			AND shown.role='root' AND shown.project_id=original.project_id AND shown.task_id=q.parent_id
			AND shown.room_id='dm:operator:root'
		WHERE q.parent_id=? AND q.assessment_id IS NULL
			AND (shown.id IS NOT NULL OR (q.root_message_id IS NULL AND EXISTS(
				SELECT 1 FROM jobs relay WHERE relay.kind='root_worker_question' AND relay.agent_id='root'
					AND relay.project_id=original.project_id AND relay.source_id=q.po_message_id
					AND relay.task_id IS NULL AND relay.status IN ('pending','submitted','running')
					AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='job' AND r.id=relay.id)
			)))`,
		func(row *sql.Rows) (string, error) {
			var report string
			err := row.Scan(&report)
			return report, err
		}, j.Agent, j.Project, j.Task)
	if err != nil {
		return false, err
	}
	for _, report := range reports {
		if _, current, err := productReceiptFor(tx, j.Task, j.Project, j.Agent, report); err != nil || current {
			return current, err
		}
	}
	return false, nil
}

// endProductQuestionRelay leaves normal project work in control unless the parent
// already settled into a passive wait for a product question.
func endProductQuestionRelay(tx *sql.Tx, relayID string, uncertain bool) error {
	var parent, project, po, report string
	err := tx.QueryRow(`SELECT q.parent_id,m.project_id,m.sender,q.report_id
		FROM jobs relay
		JOIN po_product_questions q ON q.po_message_id=relay.source_id
		JOIN messages m ON m.id=q.po_message_id AND m.project_id=relay.project_id AND m.task_id=q.parent_id
			AND m.recipient='root' AND m.role='po'
		WHERE relay.id=? AND relay.kind='root_worker_question' AND relay.agent_id='root'
			AND relay.task_id IS NULL AND q.root_message_id IS NULL
			AND (relay.status='uncertain' OR (relay.status='completed' AND COALESCE(relay.diagnostic,'')<>''))
	`, relayID).Scan(&parent, &project, &po, &report)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	message := "Root could not relay the product question to the operator. The question remains unanswered."
	if uncertain {
		message = "Root's product question relay has an uncertain outcome. No operator answer is recorded."
	}
	if err := workflowNotice(tx, project, "product-question-relay-ended:"+relayID, message); err != nil {
		return err
	}
	_, current, err := productReceiptFor(tx, parent, project, po, report)
	if err != nil || !current {
		return err
	}
	waiting, err := waitingForProductQuestion(tx, job{Task: parent, Project: project, Agent: po})
	if err != nil || waiting {
		return err
	}
	_, err = tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=? AND project_id=? AND owner_id=? AND status='assigned'
		AND EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=? AND project_id=?)
		AND NOT EXISTS(SELECT 1 FROM approvals WHERE task_id=? AND status='pending')
		AND NOT EXISTS(SELECT 1 FROM jobs active
			WHERE active.status IN ('pending','submitted','running','uncertain')
				AND (active.task_id=? OR active.task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?)))`,
		parent, project, po, "product-question-wait:"+parent, project, parent, parent, parent)
	return err
}
