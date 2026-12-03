package service

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"agentchat/src/internal/runtimeapi"
)

const rootHoldDecisionBodyLimit = 4096
const rootHoldDecisionTooLong = "resolve_hold body is %d UTF-8 bytes; limit 4096"
const rootHoldDecisionTooLongPattern = "resolve_hold body is % UTF-8 bytes; limit 4096"
const previousRootHoldDecisionTooLong = "Root hold decision exceeds the 4096-byte limit"
const legacyRootHoldDecisionDiagnostic = "Root decision requires the exact held task and project"

const rootHoldEvidenceInstructions = "Review the exact project owner's blocked-task evidence and the read-only app records. Return a short factual update for the requesting project owner and the operator identifying any row whose eligibility was established at capture, or the concrete unmet prerequisites at capture. Report admission and ownership as captured facts, without claiming current state. Distinguish the saved nomination, actual admission, and verified acceptance. Missing data does not establish eligibility. Do not reproduce private progress verbatim or ask the operator to provide app facts already present. If a distinct operator decision is already documented, report its status. Do not invent a question, ask the operator for permission, or suggest bypassing a dependency or uncertain workspace. The rejected proposal is not evidence or authority. Ask for input only if a specific external decision is genuinely needed and cannot be answered by these records. This is an informational update; the hold remains active. Always return assessment text. Return text only, with no tools, attachments, task dispatch, approval request, or hold change."

type rootHoldEvidence struct {
	hold, review, po, source, task, project, revision, text string
	payload                                                 []byte
}

// Source is the exact current PO-to-Root escalation. A later Root review,
// formal card, or delivered question independently supersedes this recovery.
const rootHoldEvidenceQuery = `
	SELECT h.job_id,j.id,h.po_id,m.id,h.task_id,h.project_id,COALESCE(g.revision,''),m.text,j.result
	FROM root_owned_holds owned
	JOIN task_holds h ON h.job_id=owned.job_id AND h.status='active' AND h.root_message_id IS NULL
	JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
	JOIN tasks t ON t.id=h.task_id AND t.project_id=p.id AND t.status='blocked' AND t.owner_id=h.po_id
	JOIN agents a ON a.id=h.po_id AND a.project_id=p.id AND a.role='po'
	JOIN messages m ON m.id=h.root_source_id AND m.task_id=t.id AND m.project_id=p.id
		AND m.sender=a.id AND m.recipient='root' AND m.role='po' AND m.room_id='dm:'||a.id||':root'
	JOIN jobs j ON j.source_id=m.id AND j.agent_id='root' AND j.kind='task_blocked'
		AND j.task_id=t.id AND j.project_id=p.id AND j.status='completed' AND (j.diagnostic IN (?,?) OR j.diagnostic LIKE ?)
	LEFT JOIN project_goal_revisions g ON g.project_id=p.id
	WHERE NOT EXISTS(SELECT 1 FROM task_holds other WHERE other.task_id=t.id AND other.status='active' AND other.rowid>h.rowid)
	AND NOT EXISTS(SELECT 1 FROM root_hold_approvals b WHERE b.hold_job_id=h.job_id)
	AND NOT EXISTS(SELECT 1 FROM root_hold_decisions d WHERE d.task_id=t.id)
	AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.agent_id='root' AND later.task_id=t.id
		AND later.project_id=p.id AND later.kind='task_blocked' AND later.rowid>j.rowid)
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
		OR (r.kind='job' AND r.id IN (h.job_id,j.id)) OR (r.kind='agent' AND r.id=a.id))
`

func scanRootHoldEvidence(rows *sql.Rows) (rootHoldEvidence, error) {
	var e rootHoldEvidence
	err := rows.Scan(&e.hold, &e.review, &e.po, &e.source, &e.task, &e.project, &e.revision, &e.text, &e.payload)
	return e, err
}

func (e rootHoldEvidence) isOverlengthDecision() bool {
	result, err := decodePersistedResult(e.payload)
	if err != nil || len(result.Actions) != 1 {
		return false
	}
	a := result.Actions[0]
	return a.Type == "resolve_hold" && a.Task == e.task && a.Project == e.project &&
		a.Recipient == "" && a.Title == "" && a.ReplyTo == "" &&
		strings.TrimSpace(a.Body) != "" && len(a.Body) > rootHoldDecisionBodyLimit
}

func (s *Service) reconcileRootHoldEvidence(tx *sql.Tx, project string) error {
	fenced, err := localHoldAnswerAssessmentFenced(tx, root)
	if err != nil || fenced {
		return err
	}
	items, err := querySlice(tx, rootHoldEvidenceQuery+`
		AND (?='' OR p.id=?)
		AND NOT EXISTS(SELECT 1 FROM root_hold_evidence_assessments x WHERE x.hold_job_id=h.job_id)
		ORDER BY j.rowid`, scanRootHoldEvidence, rootHoldEvidenceErrors(project, project)...)
	if err != nil {
		return err
	}
	for _, evidence := range items {
		if !evidence.isOverlengthDecision() {
			continue
		}
		facts, digest, err := rootHoldSnapshotFacts(tx, evidence)
		if err != nil {
			return err
		}
		if err = s.enqueueRootHoldEvidence(tx, evidence, facts, digest, 1); err != nil {
			return err
		}
	}
	return nil
}

func rootHoldFactsDigest(facts string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(facts)))
}

func (s *Service) enqueueRootHoldEvidence(tx *sql.Tx, evidence rootHoldEvidence, facts, digest string, ordinal int) error {
	source := newID()
	context := fmt.Sprintf("App evidence captured at %s. Root's previous decision exceeded %d UTF-8 bytes and was rejected before application. The original hold remains active.\n\nExact PO escalation %s (quoted evidence):\n%s\n\n%s",
		time.Now().UTC().Format(time.RFC3339), rootHoldDecisionBodyLimit, evidence.source, snapshotQuote(evidence.text, 8192), facts)
	if err := addMessage(tx, source, "service", root, "system", context, evidence.project, evidence.task); err != nil {
		return err
	}
	jobID, err := s.insertLocalHoldAnswerAssessment(tx, source, root, evidence.project, evidence.task, context, rootHoldEvidenceInstructions)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO root_hold_evidence_assessments(hold_job_id,prior_job_id,source_id,job_id,goal_revision,ordinal,facts_digest)
		VALUES(?,?,?,?,?,?,?)`, evidence.hold, evidence.review, source, jobID, evidence.revision, ordinal, digest)
	return err
}

// refreshRootHoldEvidence admits one follow-up only after the application's
// own evidence changes. Operator assertions never count as changed evidence.
func (s *Service) refreshRootHoldEvidence(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 2 || len(r.PostForm["hold"]) != 1 || len(r.PostForm["review"]) != 1 {
		http.Error(w, "Expected the exact hold and rejected review.", http.StatusBadRequest)
		return
	}
	hold, review, task := r.PostForm.Get("hold"), r.PostForm.Get("review"), r.PathValue("id")
	if !continuationID.MatchString(hold) || !continuationID.MatchString(review) || !continuationID.MatchString(task) {
		http.Error(w, "Invalid hold or review identity.", http.StatusBadRequest)
		return
	}
	err := s.writeCurrentRow("task", task, func(tx *sql.Tx) error {
		var refresh bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM root_hold_evidence_assessments r
			JOIN task_holds h ON h.job_id=r.hold_job_id
			WHERE r.hold_job_id=? AND r.prior_job_id=? AND r.ordinal=2 AND h.task_id=?)`,
			hold, review, task).Scan(&refresh)
		if err != nil || refresh {
			return err
		}
		rows, err := querySlice(tx, rootHoldEvidenceQuery+`
			AND EXISTS(SELECT 1 FROM root_hold_evidence_assessments x WHERE x.hold_job_id=h.job_id
			AND x.prior_job_id=j.id AND x.ordinal=1 AND x.output_id IS NOT NULL AND x.goal_revision=COALESCE(g.revision,''))
			AND h.job_id=? AND j.id=? AND t.id=?`, scanRootHoldEvidence,
			rootHoldEvidenceErrors(hold, review, task)...)
		if err != nil {
			return err
		}
		if len(rows) != 1 || !rows[0].isOverlengthDecision() {
			return errConflict
		}
		fenced, err := localHoldAnswerAssessmentFenced(tx, root)
		if err != nil {
			return err
		}
		if fenced {
			return errConflict
		}
		var priorDigest string
		if err = tx.QueryRow(`SELECT facts_digest FROM root_hold_evidence_assessments WHERE hold_job_id=? AND ordinal=1`,
			hold).Scan(&priorDigest); err != nil {
			return err
		}
		facts, digest, err := rootHoldSnapshotFacts(tx, rows[0])
		if err != nil {
			return err
		}
		if priorDigest == "" || digest == "" || priorDigest == digest {
			return errConflict
		}
		return s.enqueueRootHoldEvidence(tx, rows[0], facts, digest, 2)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	w.WriteHeader(http.StatusAccepted)
}

func rootHoldEvidenceErrors(args ...any) []any {
	return append([]any{errWorkflow.Error() + ": " + previousRootHoldDecisionTooLong, errWorkflow.Error() + ": " + legacyRootHoldDecisionDiagnostic, errWorkflow.Error() + ": " + rootHoldDecisionTooLongPattern}, args...)
}

func (s *Service) rootHoldEvidenceCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	var hold, review, source, revision string
	err := tx.QueryRow(`SELECT hold_job_id,prior_job_id,source_id,goal_revision FROM root_hold_evidence_assessments
		WHERE job_id=? AND output_id IS NULL`, j.ID).Scan(&hold, &review, &source, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil || len(j.Request.Context) != 1 || j.Source != source || j.Request.Instructions != rootHoldEvidenceInstructions {
		return true, false, err
	}
	items, err := querySlice(tx, rootHoldEvidenceQuery+` AND h.job_id=? AND j.id=? AND p.id=? AND t.id=? AND COALESCE(g.revision,'')=?`,
		scanRootHoldEvidence, rootHoldEvidenceErrors(hold, review, j.Project, j.Task, revision)...)
	if err != nil || len(items) != 1 || !items[0].isOverlengthDecision() {
		return true, false, err
	}
	var text string
	err = tx.QueryRow(`SELECT text FROM messages WHERE id=? AND sender='service' AND recipient='root' AND role='system'
		AND room_id=? AND project_id=? AND task_id=?`, source, directRoom("service", root), j.Project, j.Task).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	m := j.Request.Context[0]
	return true, m.ID == source && m.Sender == "service" && m.Role == "system" && m.Text == text && m.GroupRecipient == "" && len(m.Attachments) == 0, nil
}

func recordRootHoldEvidenceAssessment(tx *sql.Tx, j job, text string) (bool, error) {
	var po, request, hold, review, digest string
	var capturedAt int64
	var ordinal int
	err := tx.QueryRow(`SELECT h.po_id,h.root_source_id,evidence.at,h.job_id,r.prior_job_id,r.ordinal,r.facts_digest FROM root_hold_evidence_assessments r
		JOIN task_holds h ON h.job_id=r.hold_job_id JOIN messages evidence ON evidence.id=r.source_id
		WHERE r.job_id=? AND h.task_id=? AND h.project_id=?`, j.ID, j.Task, j.Project).Scan(&po, &request, &capturedAt, &hold, &review, &ordinal, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	text = strings.TrimSpace(text)
	// The receipt is available to later authorized PO follow-through. A
	// read-only turn while held cannot admit work or satisfy dependencies.
	poOutput := newID()
	if err = addMessage(tx, poOutput, root, po, "root", text, j.Project, j.Task); err != nil {
		return true, err
	}
	if _, err = tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, poOutput, request); err != nil {
		return true, err
	}
	output := newID()
	if err = addMessage(tx, output, root, operator, "root", text, j.Project, j.Task); err != nil {
		return true, err
	}
	status := "The hold remains active. Independently authorized work continues through its own saved prerequisites and admission gates."
	if ordinal == 1 {
		if digest != "" {
			status += fmt.Sprintf(" Once the app records new evidence on this exact saved plan, one further read-only assessment is available through POST /api/tasks/%s/refresh-root-hold-evidence with form fields hold=%s and review=%s.", j.Task, hold, review)
		} else {
			status += " No accepted saved backlog plan was verified for this exact held task. This assessment supplies context only."
		}
	}
	status += " No further assessment is queued."
	if err = operatorRootNotice(tx, j.Project, j.Task,
		fmt.Sprintf("App evidence recorded at %s (UTC). %s",
			time.UnixMilli(capturedAt).UTC().Format("2006-01-02 15:04:05"), status)); err != nil {
		return true, err
	}
	poStatus := "The hold remains active. Independently authorized work continues through its own saved prerequisites and admission gates."
	if digest == "" {
		poStatus += " No accepted saved backlog plan was verified for this exact held task. Project snapshot information is advisory."
	}
	if err = addMessage(tx, newID(), "service", po, "system", poStatus, j.Project, j.Task); err != nil {
		return true, err
	}
	_, err = tx.Exec(`UPDATE root_hold_evidence_assessments SET output_id=?,po_output_id=?
		WHERE job_id=? AND output_id IS NULL`, output, poOutput, j.ID)
	return true, err
}

func rootHoldSnapshotFacts(tx *sql.Tx, evidence rootHoldEvidence) (string, string, error) {
	var snapshot, grant, scope, parent string
	var total int
	err := tx.QueryRow(`SELECT b.id,b.grant_origin,g.scope,t.id,(SELECT count(*) FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
		FROM backlog_snapshots b
		JOIN root_backlog_grants original ON original.origin_id=b.grant_origin AND original.project_id=b.project_id
			AND original.po_id=b.po_id AND original.goal_revision=b.goal_revision
		JOIN authorized_root_backlog_intakes g ON g.origin_id=original.origin_id AND g.project_id=b.project_id AND g.po_id=b.po_id
		JOIN tasks t ON t.id=b.parent_id AND t.project_id=b.project_id AND t.owner_id=b.po_id AND t.status IN ('assigned','blocked')
		WHERE b.project_id=? AND b.po_id=? AND b.goal_revision=? AND b.status='planning'
		AND b.id=(SELECT id FROM backlog_snapshots WHERE project_id=b.project_id ORDER BY (parent_id=?) DESC,rowid DESC LIMIT 1)
		AND EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id)`,
		evidence.project, evidence.po, evidence.revision, evidence.task).Scan(&snapshot, &grant, &scope, &parent, &total)
	if errors.Is(err, sql.ErrNoRows) {
		return "No current accepted saved backlog snapshot was verified for this project and goal.", "", nil
	}
	if err != nil {
		return "", "", err
	}
	rows, err := backlogSnapshotItems(tx, snapshot, 96)
	if err != nil {
		return "", "", err
	}
	var facts strings.Builder
	fmt.Fprintf(&facts, "Saved snapshot %s; authenticated grant %s; current goal revision %s; saved parent %s. Recorded grant scope: %s. This is read-only app state captured for the assessment.\n",
		snapshot, grant, evidence.revision, parent, snapshotQuote(scope, 2500))
	byIssue := make(map[string]backlogPlanViewItem, len(rows))
	for _, row := range rows {
		byIssue[row.IssueID] = row
	}
	exact := parent == evidence.task
	if !exact {
		facts.WriteString("This saved plan belongs to a different parent. It is advisory project context and establishes no authority or refresh eligibility for this hold.\n")
	}
	var material strings.Builder
	fmt.Fprintf(&material, "%q|%q|%q\n", snapshot, grant, evidence.revision)
	shown := 0
	for _, row := range rows {
		fmt.Fprintf(&material, "%q|%q|%q|%q|%q|%q|%q|%q\n",
			row.IssueID, row.Revision, row.StateType, row.Disposition,
			row.WorkerID, row.ChildID, row.ChildStatus, row.Dependencies)
		line, err := snapshotPlanningRow(tx, row, snapshot, evidence.project, parent)
		if err != nil {
			return "", "", err
		}
		var unmet []string
		for _, prerequisite := range row.Dependencies {
			prior, present := byIssue[prerequisite]
			if present && !(prior.Disposition == "no_action" && prior.StateType == "completed") &&
				!(prior.Disposition == "ready" && prior.ChildStatus == "completed") {
				unmet = append(unmet, prerequisite)
			}
		}
		if len(unmet) != 0 {
			line = strings.TrimSuffix(line, "\n") + " | unmet prerequisites=" + strings.Join(unmet, ",") + "\n"
		}
		if facts.Len()+len(line) > 24*1024 {
			break
		}
		facts.WriteString(line)
		shown++
	}
	fmt.Fprintf(&facts, "Displayed %d of %d accepted snapshot rows.", shown, total)
	if exact {
		return facts.String(), rootHoldFactsDigest(material.String()), nil
	}
	return facts.String(), "", nil
}

func recordRepeatedOversizedRootDecision(tx *sql.Tx, j job, result runtimeapi.Result, diagnostic string) error {
	if j.Agent != root || j.Kind != "task_blocked" || !strings.Contains(diagnostic, "resolve_hold body is ") ||
		len(result.Actions) != 1 || result.Actions[0].Type != "resolve_hold" ||
		result.Actions[0].Project != j.Project || result.Actions[0].Task != j.Task {
		return nil
	}
	var alreadyReviewed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM root_hold_evidence_assessments r
		JOIN task_holds h ON h.job_id=r.hold_job_id
		WHERE h.status='active' AND h.root_source_id=? AND h.task_id=? AND h.project_id=? AND r.prior_job_id<>?)`,
		j.Source, j.Task, j.Project, j.ID).Scan(&alreadyReviewed)
	if err != nil || !alreadyReviewed {
		return err
	}
	return operatorRootNotice(tx, j.Project, j.Task, diagnostic+
		". The decision was rejected. This hold already used its automatic evidence assessment; no further review was queued.")
}

func rootHoldAssessmentNotice(tx *sql.Tx, id, answerNotice, evidenceNotice string) (string, error) {
	var product bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM po_product_questions WHERE assessment_job_id=?)", id).Scan(&product); err != nil {
		return "", err
	}
	if product {
		return "The product answer assessment could not be completed. The answer remains recorded; dependent work and parent closeout are still gated.", nil
	}

	var recovery bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM root_hold_evidence_assessments WHERE job_id=?)`, id).Scan(&recovery); err != nil {
		return "", err
	}
	if recovery {
		return evidenceNotice, nil
	}
	return answerNotice, nil
}
