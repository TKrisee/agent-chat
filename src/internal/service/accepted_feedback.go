package service

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const acceptedFeedbackCue = "operator_feedback"
const acceptedFeedbackCommand = "/review-accepted-report"
const legacyAcceptedFeedbackInstructions = "Review only the exact accepted deliverables and same-issue prior answers supplied here. Decide whether an authenticated same-goal-revision answer already settles the actual question about these deliverables. Earlier answers labeled historical provide background only. If no further choice is needed, record why in plain text. Otherwise use one request_product_choice action for this exact project with an operator-facing title and body, typed single or multiple choice, and reference_ids selecting only exact original attachment IDs from the new accepted report. Explain how each option maps to the attached evidence. Do not copy private notes into the operator-facing card. Use empty recipient, task, reply_to and depends_on. The question is informational only and grants no work, approvals, or disposition. Return a substantive private rationale, no new attachments, and do not use tools."
const acceptedFeedbackInstructions = "Review only the exact accepted deliverables and same-issue prior answers supplied here. Decide whether an authenticated same-goal-revision answer already settles the actual question about these deliverables. Earlier answers labeled historical provide background only. If no further choice is needed, record why in plain text. Otherwise ask one informational question and explain how each option maps to the new accepted report evidence. Keep private notes out of the operator-facing question. The question grants no work, approvals, or disposition. Return a substantive private rationale, no new attachments, and do not use tools."

const acceptedFeedbackReferenceDiagnostic = "the feedback choice can share only distinct originals from its exact accepted report"
const acceptedFeedbackReferenceCorrection = acceptedFeedbackInstructions + "\n\nThe previous question did not apply because a reference ID was not one of the offered files from this report. Use only the exact offered attachment IDs from the new accepted report. Historical attachment IDs are context. Reassess the choice from the evidence."
const acceptedFeedbackAnswerInstructions = "Record what the exact authenticated operator selection supplies for this accepted report in plain text. This is informational only. Do not start work, change tasks, use tools, return actions, or attach files."

const acceptedFeedbackSchema = `
CREATE TABLE IF NOT EXISTS accepted_report_feedback (
 report_id TEXT PRIMARY KEY REFERENCES messages(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 goal_revision TEXT NOT NULL CHECK(goal_revision<>''),
 assessment_id TEXT REFERENCES messages(id),
 question_id TEXT UNIQUE REFERENCES messages(id),
 answer_job_id TEXT UNIQUE REFERENCES jobs(id),
 acknowledgment_id TEXT REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS accepted_report_feedback_reference_corrections (
 report_id TEXT PRIMARY KEY REFERENCES accepted_report_feedback(report_id),
 prior_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 replacement_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS accepted_report_feedback_schema_recoveries (
 report_id TEXT PRIMARY KEY REFERENCES accepted_report_feedback(report_id),
 prior_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 replacement_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 request_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
`

type acceptedFeedbackReport struct {
	ids      []string
	text     string
	revision string
}

// The originating assignment or saved snapshot pins the accepted work to
// a goal revision without requiring that its parent be eligible to run.
func acceptedFeedbackReportRevision(tx *sql.Tx, project, po, report string) (string, error) {
	var revision string
	err := tx.QueryRow(`SELECT COALESCE(NULLIF(d.goal_revision,''),snapshot.goal_revision,'')
	FROM accepted_task_reports accepted
	JOIN tasks child ON child.id=accepted.task_id AND child.project_id=? AND child.owner_id=?
	JOIN po_work_items item ON item.child_task_id=child.id
	LEFT JOIN direct_root_assignments d ON d.task_id=item.parent_task_id AND d.project_id=child.project_id AND d.po_id=child.owner_id
	LEFT JOIN backlog_snapshot_issues row ON row.child_id=child.id
	LEFT JOIN backlog_snapshots snapshot ON snapshot.id=row.snapshot_id AND snapshot.parent_id=item.parent_task_id
	 AND snapshot.project_id=child.project_id AND snapshot.po_id=child.owner_id
	WHERE accepted.message_id=?`, project, po, report).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return revision, err
}

func readAcceptedFeedbackReport(tx *sql.Tx, project, po, report string) (acceptedFeedbackReport, error) {
	var revision string
	err := tx.QueryRow(`SELECT g.revision FROM projects p
	 JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
	 JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
	 JOIN project_goal_revisions g ON g.project_id=p.id AND g.revision<>''
	 WHERE p.id=? AND p.po_id=? AND p.stopped=0
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)`, project, po).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return acceptedFeedbackReport{}, workItemPlanning("the project owner or active goal is unavailable for accepted report feedback")
	}
	if err != nil {
		return acceptedFeedbackReport{}, err
	}
	pinned, err := acceptedFeedbackReportRevision(tx, project, po, report)
	if err != nil {
		return acceptedFeedbackReport{}, err
	}
	if pinned != revision {
		return acceptedFeedbackReport{}, workItemPlanning("the accepted report is unavailable in the current goal revision")
	}
	ids, text, err := candidateReportEvidence(tx, project, po, []string{report})
	return acceptedFeedbackReport{ids: ids, text: text, revision: revision}, err
}

type acceptedFeedbackPriorAnswer struct {
	report, shown, answer, question, reply, revision string
}

// Old and new cards have different ledgers. Both must tie an authenticated
// operator reply to the exact card, accepted report and current PO.
func acceptedFeedbackPrior(tx *sql.Tx, project, po, report string) ([]acceptedFeedbackPriorAnswer, error) {
	return querySlice(tx, `WITH same_issue AS (
	 SELECT work.child_task_id FROM accepted_task_reports current
	 JOIN project_tracked_issue_work issue ON issue.child_task_id=current.task_id AND issue.project_id=? AND issue.source<>'' AND issue.issue_id<>''
	 JOIN project_tracked_issue_work work ON work.project_id=issue.project_id AND work.source=issue.source AND work.issue_id=issue.issue_id
	 WHERE current.message_id=? AND work.child_task_id<>current.task_id
	), prior_cards AS (
	 SELECT q.report_id,q.po_message_id,q.root_message_id,q.answer_id,q.parent_id,'' AS revision
	 FROM po_product_questions q JOIN accepted_task_reports saved ON saved.message_id=q.report_id
	 JOIN same_issue i ON i.child_task_id=saved.task_id
	 JOIN po_work_items item ON item.child_task_id=saved.task_id AND item.parent_task_id=q.parent_id
	 UNION ALL
	 SELECT f.report_id,card.origin_id,f.question_id,card.answer_id,NULL,f.goal_revision
	 FROM accepted_report_feedback f JOIN accepted_task_reports saved ON saved.message_id=f.report_id
	 JOIN same_issue i ON i.child_task_id=saved.task_id
	 JOIN product_choice_cards card ON card.message_id=f.question_id
	 JOIN jobs review ON review.id=f.review_job_id AND review.project_id=? AND review.agent_id=? AND review.task_id IS NULL
	  AND review.kind=? AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
	)
	SELECT c.report_id,shown.id,answer.id,shown.text,answer.text,c.revision
	FROM prior_cards c
	JOIN messages author ON author.id=c.po_message_id AND author.project_id=? AND author.sender=? AND author.recipient='root'
	 AND author.role='po' AND author.task_id IS c.parent_id AND author.room_id=?
	JOIN messages shown ON shown.id=c.root_message_id AND shown.project_id=author.project_id AND shown.task_id IS c.parent_id
	 AND shown.sender='root' AND shown.recipient='operator' AND shown.role='root' AND shown.room_id='dm:operator:root'
	JOIN message_replies edge ON edge.parent_id=shown.id AND edge.message_id=c.answer_id
	JOIN messages answer ON answer.id=edge.message_id AND answer.sender='operator' AND answer.recipient='root'
	 AND answer.role='operator' AND answer.room_id=shown.room_id AND answer.seq>shown.seq
	WHERE answer.seq<(SELECT seq FROM messages WHERE id=?)
	ORDER BY answer.seq DESC LIMIT 3`, func(r *sql.Rows) (acceptedFeedbackPriorAnswer, error) {
		var v acceptedFeedbackPriorAnswer
		err := r.Scan(&v.report, &v.shown, &v.answer, &v.question, &v.reply, &v.revision)
		return v, err
	}, project, report, project, po, runtimeapi.AcceptedReportFeedbackKind, project, po, directRoom(po, root), report)
}

func (s *Service) feedbackAttachments(tx *sql.Tx, message string, ids []string, budget *evidenceBudget, textRemaining *int) ([]runtimeapi.AttachmentRef, error) {
	files, err := querySlice(tx, `SELECT a.id,a.name,a.media_type,length(a.content),substr(a.content,1,512)
	 FROM message_attachments l JOIN attachments a ON a.id=l.attachment_id WHERE l.message_id=? ORDER BY a.id`,
		func(r *sql.Rows) (rootEvidenceFile, error) {
			var f rootEvidenceFile
			var header []byte
			err := r.Scan(&f.ref.ID, &f.ref.Name, &f.ref.MediaType, &f.size, &header)
			f.extension = evidenceImageExtension(header)
			return f, err
		}, message)
	if err != nil {
		return nil, err
	}
	var refs []runtimeapi.AttachmentRef
	for _, f := range files {
		if !slices.Contains(ids, f.ref.ID) {
			continue
		}
		next := *budget
		isImage := f.extension != ""
		if !isImage {
			if *textRemaining == 0 || f.size > min(poAttachmentTextFileLimit, *textRemaining) {
				continue
			}
			var err error
			f.ref.InlineText, err = poAttachmentText(tx, message, f.ref.ID, min(poAttachmentTextFileLimit, *textRemaining))
			if err != nil {
				return nil, err
			}
			if f.ref.InlineText == nil {
				continue
			}
		}
		next.add(f.size, isImage)
		if !next.fits() {
			continue
		}
		*budget = next
		if !isImage {
			*textRemaining -= f.size
		}
		f.ref.Path = filepath.Join(s.dir, "attachments", f.ref.ID+f.extension)
		refs = append(refs, f.ref)
	}
	return refs, nil
}

func (s *Service) acceptedFeedbackContext(tx *sql.Tx, project, po, report string) ([]runtimeapi.Message, error) {
	evidence, err := readAcceptedFeedbackReport(tx, project, po, report)
	if err != nil {
		return nil, err
	}
	var budget evidenceBudget
	remaining := poAttachmentTextTurnLimit
	refs, err := s.feedbackAttachments(tx, report, evidence.ids, &budget, &remaining)
	if err != nil {
		return nil, err
	}
	context := []runtimeapi.Message{{ID: report, Sender: po, Role: "po", Text: evidence.text, Attachments: refs}}
	previous, err := acceptedFeedbackPrior(tx, project, po, report)
	if err != nil {
		return nil, err
	}
	for _, prior := range previous {
		ids, _, err := candidateReportEvidence(tx, project, po, []string{prior.report})
		if errors.Is(err, errWorkflow) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pinned, err := acceptedFeedbackReportRevision(tx, project, po, prior.report)
		if err != nil {
			return nil, err
		}
		authority := "Same-goal-revision earlier question and authenticated quoted answer. Assess whether it actually resolves the new report."
		if pinned != evidence.revision || (prior.revision != "" && prior.revision != evidence.revision) {
			authority = "Historical earlier question and authenticated quoted answer, with different or unverified goal revision. Use as background only. It cannot resolve the current choice."
		}
		priorFiles, err := s.feedbackAttachments(tx, prior.shown, ids, &budget, &remaining)
		if err != nil {
			return nil, err
		}
		context = append(context, runtimeapi.Message{ID: prior.shown, Sender: root, Role: "root",
			Text:        fmt.Sprintf("%s\nEarlier report %s\nQuestion: %s\nOperator answer %s: %s", authority, prior.report, prior.question, prior.answer, prior.reply),
			Attachments: priorFiles})
	}
	return context, nil
}

// A configured route must resolve to the enabled loopback endpoint selected
// on the owner record. Never substitute managed Codex for a configured route.
func acceptedFeedbackProvider(tx *sql.Tx, po string) (agent, error) {
	a, err := getAgent(tx, po)
	if err != nil || a.Provider == "" {
		return a, err
	}
	var enabled bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_model_providers
	 WHERE id=? AND enabled=1 AND port=?)`, a.Provider, a.ProviderPort).Scan(&enabled)
	if err == nil && (!enabled || !strings.HasPrefix(a.Provider, "local:") ||
		!clientID.MatchString(strings.TrimPrefix(a.Provider, "local:")) || a.Model == "") {
		err = workItemPlanning("the appointed PO's configured model provider is unavailable for feedback; restore its approved local route before retrying")
	}
	return a, err
}

func acceptedFeedbackProviderMatches(req runtimeapi.Request, owner agent) bool {
	provider := ""
	if owner.Provider != "" {
		provider = "agentchat-local"
	}
	return req.Provider == provider && req.ProviderID == owner.Provider && req.ProviderPort == owner.ProviderPort && req.Model == owner.Model
}

func (s *Service) insertAcceptedFeedbackJob(tx *sql.Tx, project, source, kind, instruction string, owner agent, context []runtimeapi.Message) (string, error) {
	id := newID()
	req := runtimeapi.Request{ID: id, AgentID: owner.ID, Role: "po", ProjectID: project, Kind: kind,
		Workspace: s.workspace("_accepted_feedback_" + id), Model: owner.Model, Effort: owner.Effort, Context: context, Instructions: instruction}
	if owner.Provider != "" {
		req.Provider, req.ProviderID, req.ProviderPort = "agentchat-local", owner.Provider, owner.ProviderPort
	}
	return id, insertQueuedJob(tx, req, source)
}

func acceptedFeedbackCanRebind(tx *sql.Tx, earlier string, owner agent) (bool, error) {
	prior, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", earlier))
	if err != nil {
		return false, err
	}
	if prior.Status == "uncertain" {
		return false, workItemPlanning("the existing feedback turn has an uncertain result")
	}
	var diagnostic string
	if err := tx.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", earlier).Scan(&diagnostic); err != nil {
		return false, err
	}
	if prior.Status != "pending" && !(prior.Status == "completed" && diagnostic != "") {
		return false, nil
	}
	if err := prior.decodeRequest(); err != nil {
		return false, err
	}
	if acceptedFeedbackProviderMatches(prior.Request, owner) {
		if prior.Status == "completed" && diagnostic != "" {
			return false, workItemPlanning("the existing feedback turn ended with a diagnostic under the current model route")
		}
		return false, nil
	}
	return true, nil
}

func supersedeAcceptedFeedbackPending(tx *sql.Tx, earlier string) error {
	// Keep the old job for inspection and one card and vote per report.
	_, err := tx.Exec(`UPDATE jobs SET status='completed',
	 diagnostic='Accepted report feedback was superseded after the appointed PO model route changed.'
	 WHERE id=? AND status='pending'`, earlier)
	return err
}

func (s *Service) enqueueAcceptedFeedback(tx *sql.Tx, project, po, report, recovery string) (bool, error) {
	evidence, err := readAcceptedFeedbackReport(tx, project, po, report)
	if err != nil {
		return false, err
	}
	var legacy bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_product_questions WHERE report_id=?)", report).Scan(&legacy); err != nil || legacy {
		return false, err
	}
	var earlier, earlierStatus, assessed, question string
	err = tx.QueryRow(`SELECT f.review_job_id,prior.status,COALESCE(f.assessment_id,''),COALESCE(f.question_id,'')
	 FROM accepted_report_feedback f JOIN jobs prior ON prior.id=f.review_job_id WHERE f.report_id=?`, report).
		Scan(&earlier, &earlierStatus, &assessed, &question)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if assessed != "" {
		if question != "" {
			return s.rebindAcceptedFeedbackAnswer(tx, report, project, po, evidence.revision, question, recovery)
		}
		return false, nil
	}
	owner, err := acceptedFeedbackProvider(tx, po)
	if err != nil {
		return false, err
	}
	source := report
	schemaRecovery := earlierStatus == "uncertain"
	if earlier != "" {
		if recovery == "" {
			return false, nil
		}
		source = recovery
		if schemaRecovery {
			replace, err := s.recoverableAcceptedFeedbackSchema(tx, earlier, report, owner)
			if err != nil {
				return false, err
			}
			if !replace {
				return false, workItemPlanning("the existing feedback turn has an uncertain result and is not eligible for schema recovery")
			}
		} else {
			replace, err := acceptedFeedbackCanRebind(tx, earlier, owner)
			if err != nil || !replace {
				return false, err
			}
			if err := supersedeAcceptedFeedbackPending(tx, earlier); err != nil {
				return false, err
			}
		}
	}
	context, err := s.acceptedFeedbackContext(tx, project, po, report)
	if err != nil {
		return false, err
	}
	id, err := s.insertAcceptedFeedbackJob(tx, project, source, runtimeapi.AcceptedReportFeedbackKind, acceptedFeedbackInstructions, owner, context)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`INSERT INTO accepted_report_feedback(report_id,review_job_id,goal_revision) VALUES(?,?,?)
	 ON CONFLICT(report_id) DO UPDATE SET review_job_id=excluded.review_job_id,goal_revision=excluded.goal_revision`, report, id, evidence.revision)
	if err == nil && schemaRecovery {
		_, err = tx.Exec(`INSERT INTO accepted_report_feedback_schema_recoveries(report_id,prior_job_id,replacement_job_id,request_id)
		 VALUES(?,?,?,?)`, report, earlier, id, recovery)
	}
	return err == nil, err
}

func (s *Service) rebindAcceptedFeedbackAnswer(tx *sql.Tx, report, project, po, revision, question, recovery string) (bool, error) {
	if recovery == "" {
		return false, nil
	}
	var answer, earlier string
	err := tx.QueryRow(`SELECT card.answer_id,f.answer_job_id FROM accepted_report_feedback f
	 JOIN product_choice_cards card ON card.message_id=f.question_id AND card.answer_id IS NOT NULL
	 JOIN jobs review ON review.id=f.review_job_id AND review.project_id=? AND review.agent_id=? AND review.task_id IS NULL
	  AND review.kind=? AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
	 WHERE f.report_id=? AND f.goal_revision=? AND f.question_id=? AND f.acknowledgment_id IS NULL AND f.answer_job_id IS NOT NULL`,
		project, po, runtimeapi.AcceptedReportFeedbackKind, report, revision, question).Scan(&answer, &earlier)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, err := acceptedFeedbackProvider(tx, po)
	if err != nil {
		return false, err
	}
	replace, err := acceptedFeedbackCanRebind(tx, earlier, owner)
	if err != nil || !replace {
		return false, err
	}
	context, err := s.acceptedFeedbackAnswerContext(tx, report, project, po, question, answer)
	if err != nil {
		return false, err
	}
	if err := supersedeAcceptedFeedbackPending(tx, earlier); err != nil {
		return false, err
	}
	id, err := s.insertAcceptedFeedbackJob(tx, project, recovery, runtimeapi.AcceptedReportFeedbackAnswerKind, acceptedFeedbackAnswerInstructions, owner, context)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec("UPDATE accepted_report_feedback SET answer_job_id=? WHERE report_id=? AND answer_job_id=?", id, report, earlier)
	return err == nil, err
}

func (s *Service) requestAcceptedFeedback(tx *sql.Tx, request, text string) (bool, error) {
	fields := strings.Fields(text)
	if len(fields) != 3 || !continuationID.MatchString(fields[2]) {
		return false, fmt.Errorf("%w: use /review-accepted-report <project-id> <accepted-report-id>", errInvalid)
	}
	var po string
	err := tx.QueryRow(`SELECT p.po_id FROM projects p JOIN messages m ON m.id=? AND m.sender='operator'
	 AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root' AND m.task_id IS NULL AND m.text=?
	 WHERE p.id=? AND p.stopped=0`, request, text, fields[1]).Scan(&po)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errAbsent
	}
	if err != nil {
		return false, err
	}
	queued, err := s.enqueueAcceptedFeedback(tx, fields[1], po, fields[2], request)
	if errors.Is(err, errWorkflow) {
		return false, fmt.Errorf("%w: %s", errConflict, err)
	}
	return queued, err
}

func (s *Service) maybeEnqueueAcceptedFeedback(tx *sql.Tx, j job, actions []runtimeapi.Action) error {
	if j.Kind != "review" || !slices.ContainsFunc(actions, func(a runtimeapi.Action) bool {
		return a.Type == "report" && a.Title == acceptedFeedbackCue
	}) {
		return nil
	}
	var report string
	err := tx.QueryRow("SELECT message_id FROM accepted_task_reports WHERE job_id=? AND task_id=?", j.ID, j.Task).Scan(&report)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.enqueueAcceptedFeedback(tx, j.Project, j.Agent, report, "")
	if errors.Is(err, errWorkflow) {
		return operatorRootNotice(tx, j.Project, "", "The project owner requested feedback on an accepted report. "+err.Error()+".")
	}
	return err
}

func (s *Service) acceptedFeedbackAnswerContext(tx *sql.Tx, report, project, po, question, answer string) ([]runtimeapi.Message, error) {
	evidence, err := readAcceptedFeedbackReport(tx, project, po, report)
	if err != nil {
		return nil, err
	}
	var text, selected string
	err = tx.QueryRow(`SELECT shown.text,a.text FROM messages shown
	 JOIN product_choice_cards card ON card.message_id=shown.id AND card.answer_id=?
	 JOIN message_replies edge ON edge.parent_id=shown.id AND edge.message_id=card.answer_id
	 JOIN messages a ON a.id=edge.message_id AND a.sender='operator' AND a.recipient='root'
	  AND a.room_id=shown.room_id AND a.role='operator' AND a.seq>shown.seq AND a.project_id=shown.project_id AND a.task_id IS NULL
	 WHERE shown.id=? AND shown.sender='root' AND shown.recipient='operator' AND shown.role='root'
	  AND shown.room_id='dm:operator:root' AND shown.project_id=? AND shown.task_id IS NULL`,
		answer, question, project).Scan(&text, &selected)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errWorkflow
	}
	if err != nil {
		return nil, err
	}
	var budget evidenceBudget
	remaining := poAttachmentTextTurnLimit
	refs, err := s.feedbackAttachments(tx, question, evidence.ids, &budget, &remaining)
	if err != nil {
		return nil, err
	}
	return []runtimeapi.Message{
		{ID: question, Sender: root, Role: "root", Text: text, Attachments: refs},
		{ID: answer, Sender: operator, Role: "operator", Text: selected},
	}, nil
}

func acceptedFeedbackSourceCurrent(tx *sql.Tx, j job, report, canonical string) (bool, error) {
	if j.Kind == runtimeapi.AcceptedReportFeedbackKind && j.Request.Instructions == acceptedFeedbackReferenceCorrection {
		var proven bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accepted_report_feedback_reference_corrections c
			JOIN jobs old ON old.id=c.prior_job_id AND old.project_id=? AND old.agent_id=? AND old.kind=? AND old.diagnostic=?
			JOIN messages notice ON notice.id=? AND notice.project_id=old.project_id AND notice.sender='service'
			 AND notice.recipient='operator' AND notice.room_id='dm:operator:root' AND notice.task_id IS NULL
			WHERE c.report_id=? AND c.replacement_job_id=?)`,
			j.Project, j.Agent, j.Kind, acceptedFeedbackReferenceDiagnostic, j.Source, report, j.ID).Scan(&proven)
		return proven, err
	}
	if j.Source == canonical {
		return true, nil
	}
	var text string
	err := tx.QueryRow(`SELECT text FROM messages m WHERE m.id=? AND m.sender='operator' AND m.recipient='root'
	 AND m.role='operator' AND m.room_id='dm:operator:root' AND m.task_id IS NULL
	 AND NOT EXISTS(SELECT 1 FROM message_replies WHERE message_id=m.id)
	 AND NOT EXISTS(SELECT 1 FROM message_attachments WHERE message_id=m.id)`, j.Source).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return slices.Equal(strings.Fields(text), []string{acceptedFeedbackCommand, j.Project, report}), err
}

func (s *Service) acceptedFeedbackCurrent(tx *sql.Tx, j job) (bool, error) {
	if j.Task != "" || j.Request.ID != j.ID || j.Request.Kind != j.Kind || j.Request.AgentID != j.Agent ||
		j.Request.ProjectID != j.Project || j.Request.TaskID != "" || j.Request.Role != "po" ||
		j.Request.Workspace != s.workspace("_accepted_feedback_"+j.ID) || j.Request.Scratch != "" {
		return false, nil
	}
	owner, err := acceptedFeedbackProvider(tx, j.Agent)
	if errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
		return false, nil
	}
	if err != nil || !acceptedFeedbackProviderMatches(j.Request, owner) {
		return false, err
	}
	var report, question, revision, canonical string
	var context []runtimeapi.Message
	if j.Kind == runtimeapi.AcceptedReportFeedbackKind && (j.Request.Instructions == acceptedFeedbackInstructions || j.Request.Instructions == legacyAcceptedFeedbackInstructions || j.Request.Instructions == acceptedFeedbackReferenceCorrection) {
		err = tx.QueryRow(`SELECT report_id,goal_revision FROM accepted_report_feedback WHERE review_job_id=? AND assessment_id IS NULL`,
			j.ID).Scan(&report, &revision)
		if err == nil {
			canonical = report
			context, err = s.acceptedFeedbackContext(tx, j.Project, j.Agent, report)
		}
	} else if j.Kind == runtimeapi.AcceptedReportFeedbackAnswerKind && j.Request.Instructions == acceptedFeedbackAnswerInstructions {
		err = tx.QueryRow(`SELECT f.report_id,f.question_id,f.goal_revision,trusted.answer_id FROM accepted_report_feedback f
		JOIN product_choice_cards trusted ON trusted.message_id=f.question_id AND trusted.answer_id IS NOT NULL
		JOIN jobs assessed ON assessed.id=f.review_job_id AND assessed.agent_id=? AND assessed.project_id=? AND assessed.task_id IS NULL
		 AND assessed.status='completed' AND COALESCE(assessed.diagnostic,'')='' AND assessed.kind=?
		WHERE f.answer_job_id=? AND f.acknowledgment_id IS NULL`, j.Agent, j.Project, runtimeapi.AcceptedReportFeedbackKind, j.ID).Scan(&report, &question, &revision, &canonical)
		if err == nil {
			context, err = s.acceptedFeedbackAnswerContext(tx, report, j.Project, j.Agent, question, canonical)
		}
	} else {
		return false, nil
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errWorkflow) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sourceCurrent, err := acceptedFeedbackSourceCurrent(tx, j, report, canonical)
	if err != nil || !sourceCurrent {
		return false, err
	}
	var current bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_goal_revisions WHERE project_id=? AND revision=?)`,
		j.Project, revision).Scan(&current)
	return current && reflect.DeepEqual(j.Request.Context, context), err
}

func (s *Service) applyAcceptedFeedback(tx *sql.Tx, j job, a agent, result runtimeapi.Result, files []attachmentData) error {
	current, err := s.acceptedFeedbackCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current || a.Role != "po" || a.ID != j.Agent || len(files) != 0 || len(result.Attachments) != 0 ||
		strings.TrimSpace(result.Text) == "" || len(result.Actions) > 1 {
		return workItemPlanning("accepted report feedback requires current evidence and a substantive informational result")
	}
	if j.Kind == runtimeapi.AcceptedReportFeedbackAnswerKind {
		if len(result.Actions) != 0 {
			return workItemPlanning("the accepted report answer permits only a private text acknowledgment")
		}
		id, err := outputMessage(tx, a, a.ID, j, result.Text, nil)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE accepted_report_feedback SET acknowledgment_id=? WHERE answer_job_id=?", id, j.ID)
		return err
	}

	assessment, err := outputMessage(tx, a, a.ID, j, result.Text, nil)
	if err != nil {
		return err
	}
	var shown string
	if len(result.Actions) == 1 {
		shown, err = s.publishAcceptedFeedbackChoice(tx, j, result.Actions[0])
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec("UPDATE accepted_report_feedback SET assessment_id=?,question_id=? WHERE review_job_id=?", assessment, nullIfEmpty(shown), j.ID)
	return err
}

func (s *Service) publishAcceptedFeedbackChoice(tx *sql.Tx, j job, action runtimeapi.Action) (string, error) {
	if !runtimeapi.AcceptedReportFeedbackChoiceShape(action) || action.Project != j.Project ||
		len(action.Title) > 160 || len(action.Body) > 8192 || strings.ContainsAny(action.Title, "\r\n\x00") || strings.ContainsRune(action.Body, 0) {
		return "", workItemPlanning("the feedback choice must be a scoped informational question with exact accepted evidence")
	}
	if err := validateProductChoice(action.ProductChoice); err != nil {
		return "", err
	}
	evidence, err := readAcceptedFeedbackReport(tx, j.Project, j.Agent, j.Request.Context[0].ID)
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	for _, id := range action.ReferenceIDs {
		if seen[id] || !slices.Contains(evidence.ids, id) ||
			!slices.ContainsFunc(j.Request.Context[0].Attachments, func(ref runtimeapi.AttachmentRef) bool { return ref.ID == id }) {
			return "", workItemPlanning(acceptedFeedbackReferenceDiagnostic)
		}
		seen[id] = true
	}

	text := strings.TrimSpace(action.Title) + "\n\n" + strings.TrimSpace(action.Body)
	origin, shown := newID(), newID()
	if err := addMessage(tx, origin, j.Agent, root, "po", text, j.Project, ""); err != nil {
		return "", err
	}
	if err := addMessage(tx, shown, root, operator, "root", text, j.Project, ""); err != nil {
		return "", err
	}
	for _, id := range action.ReferenceIDs {
		if _, err := tx.Exec("INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)", shown, id); err != nil {
			return "", err
		}
	}
	return shown, persistProductChoice(tx, origin, shown, action.ProductChoice)
}

func (s *Service) routeAcceptedFeedbackChoice(tx *sql.Tx, question, answer, project string) (bool, error) {
	var report, po, revision string
	err := tx.QueryRow(`SELECT f.report_id,review.agent_id,f.goal_revision FROM accepted_report_feedback f
	 JOIN jobs review ON review.id=f.review_job_id AND review.project_id=? AND review.task_id IS NULL
	  AND review.kind=? AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
	 WHERE f.question_id=? AND f.answer_job_id IS NULL`, project, runtimeapi.AcceptedReportFeedbackKind, question).Scan(&report, &po, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	evidence, err := readAcceptedFeedbackReport(tx, project, po, report)
	if errors.Is(err, errWorkflow) || err == nil && evidence.revision != revision {
		return true, errConflict
	}
	if err != nil {
		return true, err
	}
	owner, err := acceptedFeedbackProvider(tx, po)
	if errors.Is(err, errWorkflow) {
		return true, fmt.Errorf("%w: %s", errConflict, err)
	}
	if err != nil {
		return true, err
	}
	context, err := s.acceptedFeedbackAnswerContext(tx, report, project, po, question, answer)
	if errors.Is(err, errWorkflow) {
		return true, errConflict
	}
	if err != nil {
		return true, err
	}
	id, err := s.insertAcceptedFeedbackJob(tx, project, answer, runtimeapi.AcceptedReportFeedbackAnswerKind, acceptedFeedbackAnswerInstructions, owner, context)
	if err != nil {
		return true, err
	}
	_, err = tx.Exec("UPDATE accepted_report_feedback SET answer_job_id=? WHERE question_id=? AND answer_job_id IS NULL", id, question)
	return true, err
}
