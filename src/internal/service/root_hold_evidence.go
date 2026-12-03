package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const rootHoldDecisionBodyLimit = 4096
const rootHoldDecisionTooLong = "Root hold decision exceeds the 4096-byte limit"
const legacyRootHoldDecisionDiagnostic = "Root decision requires the exact held task and project"

const rootHoldEvidenceInstructions = "Review the exact project owner's blocked-task evidence and the read-only app records. Return a short factual update for the requesting project owner and the operator identifying any row whose eligibility was established at capture, or the concrete unmet prerequisites at capture. Report admission and ownership as captured facts, without claiming current state. Distinguish the saved nomination, actual admission, and verified acceptance. Missing data does not establish eligibility. Do not reproduce private progress verbatim or ask the operator to provide app facts already present. If a distinct operator decision is needed, identify it separately and say what it would affect. The rejected proposal is not evidence or authority. Ask for input only if a specific external decision is genuinely needed and cannot be answered by these records. This is an informational update; the hold remains active. Return text only, with no tools, attachments, task dispatch, approval request, or hold change."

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
		AND j.task_id=t.id AND j.project_id=p.id AND j.status='completed' AND j.diagnostic IN (?,?)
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
		facts, err := rootHoldSnapshotFacts(tx, evidence)
		if err != nil {
			return err
		}
		source := newID()
		context := fmt.Sprintf("App evidence captured at %s. Root's previous decision exceeded %d UTF-8 bytes and was rejected before application. The original hold remains active.\n\nExact PO escalation %s (quoted evidence):\n%s\n\n%s",
			time.Now().UTC().Format(time.RFC3339), rootHoldDecisionBodyLimit, evidence.source, snapshotQuote(evidence.text, 8192), facts)
		if err = addMessage(tx, source, "service", root, "system", context, evidence.project, evidence.task); err != nil {
			return err
		}
		jobID, err := s.insertLocalHoldAnswerAssessment(tx, source, root, evidence.project, evidence.task, context, rootHoldEvidenceInstructions)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO root_hold_evidence_assessments(hold_job_id,prior_job_id,source_id,job_id,goal_revision)
			VALUES(?,?,?,?,?)`, evidence.hold, evidence.review, source, jobID, evidence.revision); err != nil {
			return err
		}
	}
	return nil
}

func rootHoldEvidenceErrors(args ...any) []any {
	return append([]any{errWorkflow.Error() + ": " + rootHoldDecisionTooLong, errWorkflow.Error() + ": " + legacyRootHoldDecisionDiagnostic}, args...)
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
	var po, request string
	var capturedAt int64
	err := tx.QueryRow(`SELECT h.po_id,h.root_source_id,evidence.at FROM root_hold_evidence_assessments r
		JOIN task_holds h ON h.job_id=r.hold_job_id JOIN messages evidence ON evidence.id=r.source_id
		WHERE r.job_id=? AND h.task_id=? AND h.project_id=?`, j.ID, j.Task, j.Project).Scan(&po, &request, &capturedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	text = fmt.Sprintf("Assessment of app evidence recorded at %s (UTC).\n\n%s\n\nThe existing hold was unchanged by this assessment.",
		time.UnixMilli(capturedAt).UTC().Format("2006-01-02 15:04:05"), strings.TrimSpace(text))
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
	_, err = tx.Exec(`UPDATE root_hold_evidence_assessments SET output_id=?,po_output_id=?
		WHERE job_id=? AND output_id IS NULL`, output, poOutput, j.ID)
	return true, err
}

func rootHoldSnapshotFacts(tx *sql.Tx, evidence rootHoldEvidence) (string, error) {
	var snapshot, grant, scope, parent string
	var total int
	err := tx.QueryRow(`SELECT b.id,b.grant_origin,g.scope,t.id,(SELECT count(*) FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
		FROM backlog_snapshots b
		JOIN root_backlog_grants original ON original.origin_id=b.grant_origin AND original.project_id=b.project_id
			AND original.po_id=b.po_id AND original.goal_revision=b.goal_revision
		JOIN authorized_root_backlog_intakes g ON g.origin_id=original.origin_id AND g.project_id=b.project_id AND g.po_id=b.po_id
		JOIN tasks t ON t.id=b.parent_id AND t.project_id=b.project_id AND t.owner_id=b.po_id AND t.status IN ('assigned','blocked')
		WHERE b.project_id=? AND b.po_id=? AND b.goal_revision=? AND b.status='planning'
		AND b.id=(SELECT id FROM backlog_snapshots WHERE project_id=b.project_id ORDER BY rowid DESC LIMIT 1)
		AND EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id)
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id)`,
		evidence.project, evidence.po, evidence.revision).Scan(&snapshot, &grant, &scope, &parent, &total)
	if errors.Is(err, sql.ErrNoRows) {
		return "No current accepted saved backlog snapshot was verified for this project and goal.", nil
	}
	if err != nil {
		return "", err
	}
	rows, err := backlogSnapshotItems(tx, snapshot, 96)
	if err != nil {
		return "", err
	}
	var facts strings.Builder
	fmt.Fprintf(&facts, "Saved snapshot %s; authenticated grant %s; current goal revision %s; saved parent %s. Recorded grant scope: %s. This is read-only app state captured for the assessment.\n",
		snapshot, grant, evidence.revision, parent, snapshotQuote(scope, 2500))
	byIssue := make(map[string]backlogPlanViewItem, len(rows))
	for _, row := range rows {
		byIssue[row.IssueID] = row
	}
	shown := 0
	for _, row := range rows {
		line, err := snapshotPlanningRow(tx, row, snapshot, evidence.project, parent)
		if err != nil {
			return "", err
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
	return facts.String(), nil
}
