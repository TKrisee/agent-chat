package service

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// oneShotCorrectionTables lists every one-shot PO correction marker. Each is
// keyed by the correction job's source_id, so a job matches at most one row.
var oneShotCorrectionTables = []struct{ table, label string }{
	{"po_plan_retirement_corrections", "plan-retirement correction"},
	{"po_artifact_rejection_corrections", "artifact-rejection correction"},
	{"po_assignment_corrections", "assignment correction"},
	{"po_child_receipt_corrections", "child-receipt correction"},
	{"po_parent_attachment_corrections", "parent-attachment correction"},
	{"po_parent_attachment_second_corrections", "second parent-attachment correction"},
}

// oneShotCorrectionSource reports which one-shot correction marker, if any,
// recorded this PO follow-up job's source.
func oneShotCorrectionSource(tx *sql.Tx, j job) (string, bool, error) {
	if j.Kind != "po_followup" || j.Source == "" {
		return "", false, nil
	}
	for _, c := range oneShotCorrectionTables {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM `+c.table+` WHERE source_id=?`, j.Source).Scan(&n); err != nil {
			return "", false, err
		}
		if n != 0 {
			return c.table, true, nil
		}
	}
	return "", false, nil
}

// escalatePreapplyCorrectionIfOneShot escalates an uncertain one-shot
// correction whose stored diagnostic is a fixed native pre-apply rejection.
// Other uncertain follow-ups keep their existing handling.
func (s *Service) escalatePreapplyCorrectionIfOneShot(tx *sql.Tx, id string) error {
	var diagnostic string
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
	if err != nil {
		return err
	}
	if err = tx.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, id).Scan(&diagnostic); err != nil {
		return err
	}
	if raw.Kind != "po_followup" || raw.Status != "uncertain" || raw.Project == "" || raw.Task == "" {
		return nil
	}
	class, rejected := preApplyRejections[diagnostic]
	if !rejected {
		return nil
	}
	table, ok, err := oneShotCorrectionSource(tx, raw.job)
	if err != nil || !ok {
		return err
	}
	// The privacy check reads the durable request context; an undecodable
	// request is treated as carrying private operator input.
	undecodable := raw.decodeRequest() != nil
	return s.escalatePreapplyCorrection(tx, raw.job, table, class, undecodable)
}

// Keys in workflow_notices. The first is the project-room facts notice and the
// escalation's idempotency key; the second binds the escalation's Root wake
// source message; the third records the one delivered Root report.
func correctionPreapplyKey(jobID string) string       { return "correction-preapply:" + jobID }
func correctionPreapplyRootKey(jobID string) string   { return correctionPreapplyRootPrefix + jobID }
func correctionPreapplyReportKey(jobID string) string { return "correction-preapply-report:" + jobID }

const correctionPreapplyRootPrefix = "correction-preapply-root:"

// escalatePreapplyCorrection tells Root and the operator once that a one-shot
// correction was rejected before apply. It leaves the correction marker, the
// job's uncertain status and every hold untouched; nothing is re-armed.
func (s *Service) escalatePreapplyCorrection(tx *sql.Tx, j job, table, class string, assumePrivate bool) error {
	var done int
	if err := tx.QueryRow(`SELECT count(*) FROM workflow_notices WHERE event_key=?`, correctionPreapplyKey(j.ID)).Scan(&done); err != nil || done != 0 {
		return err
	}
	label := table
	for _, c := range oneShotCorrectionTables {
		if c.table == table {
			label = c.label
		}
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	protected := assumePrivate
	if !protected {
		if protected, err = poHasPrivateOperatorInput(tx, j, po); err != nil {
			return err
		}
	}
	facts, err := s.preapplyCorrectionFacts(tx, j, class)
	if err != nil {
		return err
	}
	woken, err := s.wakeRootForPreapplyCorrection(tx, j, facts, protected)
	if err != nil {
		return err
	}
	if err = workflowNotice(tx, j.Project, correctionPreapplyKey(j.ID), facts.noticeText(label)); err != nil {
		return err
	}
	return addMessage(tx, newID(), "service", operator, "system", facts.operatorText(label, woken), j.Project, j.Task)
}

// preapplyFacts are computed from durable state so neither Root nor the
// operator has to infer route applicability or the workspace fence.
type preapplyFacts struct {
	job, class, status string
	reviewAvailable    bool
	fenced             bool
	held               int
}

// preapplyCorrectionFacts pins (a) whether the operator uncertain-PO review
// route would accept this job now, using the route's own eligibility and
// successor checks, and (b) whether the job fences its PO's persistent
// workspace through the claim predicate's same-agent unsettled-job fence.
// Any refusal or error from the route's checks means the route would not
// accept the job now, so it pins "not available" rather than failing.
func (s *Service) preapplyCorrectionFacts(tx *sql.Tx, j job, class string) (preapplyFacts, error) {
	f := preapplyFacts{job: j.ID, class: class}
	if _, err := tx.Exec(`SAVEPOINT correction_preapply_facts`); err != nil {
		return f, err
	}
	u, ok, err := s.uncertainPOJobEligible(tx, j.Task, j.ID, "")
	if err == nil && ok {
		_, ok, err = s.uncertainPOSuccessor(tx, j.ID, u)
		f.reviewAvailable = err == nil && ok
	}
	if _, err = tx.Exec(`ROLLBACK TO correction_preapply_facts`); err != nil {
		return f, err
	}
	if _, err = tx.Exec(`RELEASE correction_preapply_facts`); err != nil {
		return f, err
	}
	err = tx.QueryRow(`SELECT j.status,EXISTS(SELECT 1 FROM persistent_workspace_jobs WHERE job_id=j.id) AND j.status IN ('submitted','running','uncertain'),
		(SELECT count(*) FROM persistent_workspace_jobs own JOIN persistent_workspace_jobs other ON other.project_id=own.project_id AND other.agent_id=own.agent_id AND other.job_id<>own.job_id JOIN jobs x ON x.id=other.job_id AND x.status='pending' WHERE own.job_id=j.id)
		FROM jobs j WHERE j.id=?`, j.ID).Scan(&f.status, &f.fenced, &f.held)
	return f, err
}

func (f preapplyFacts) reviewSentence() string {
	if f.reviewAvailable {
		return "An uncertain-work review is available for this item."
	}
	return "No uncertain-work review is available for this item yet."
}

func (f preapplyFacts) fenceSentence() string {
	if f.fenced {
		return fmt.Sprintf("The fence on this PO workspace remains in place; %d queued PO job(s) in it wait while this item is uncertain.", f.held)
	}
	return "This job does not fence a PO workspace."
}

func (f preapplyFacts) fenceFact() string {
	if f.fenced {
		return fmt.Sprintf("yes (%d queued PO job(s) held)", f.held)
	}
	return "no"
}

// noticeText is the project-room technical notice.
func (f preapplyFacts) noticeText(label string) string {
	return fmt.Sprintf("The app rejected the native result of a one-time PO %s (job %s) before apply (class %s). Nothing was applied or replayed, and the correction will not run again automatically. The native effects remain uncertain. %s %s", label, f.job, f.class, f.fenceSentence(), f.reviewSentence())
}

// operatorText is the short factual DM. When Root was woken, Root's report
// follows in the Root conversation, so the DM does not restate the options.
func (f preapplyFacts) operatorText(label string, rootWoken bool) string {
	text := fmt.Sprintf("The app rejected the native result of a one-time PO %s (job %s) for this task before apply; nothing was applied or replayed, and the native effects remain uncertain. The technical facts are posted in the project room.", label, f.job)
	if rootWoken {
		return text + " Root was asked to assess this in your Root conversation."
	}
	return text + " " + f.fenceSentence() + " " + f.reviewSentence()
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func (f preapplyFacts) rootText() string {
	return fmt.Sprintf("A one-time PO correction for this task (job %s) was rejected by the app before apply (class %s). Nothing was applied or replayed and it will not run again automatically; native effects remain uncertain. Uncertain-work review available now: %s. PO workspace fenced by this job: %s. Do not dispatch replacement work for this item.", f.job, f.class, yesNo(f.reviewAvailable), yesNo(f.fenced))
}

// deliveryLine is appended by the service to Root's delivered report. It is
// recomputed at apply and names an option only when that option is real then.
func (f preapplyFacts) deliveryLine() string {
	line := fmt.Sprintf("Service facts at delivery (recorded by the app, not by Root): correction job %s is %s; uncertain-work review available now: %s; PO workspace fenced by this job: %s.", f.job, f.status, yesNo(f.reviewAvailable), f.fenceFact())
	if f.reviewAvailable {
		line += " Option: you can release or deny it in the uncertain-work review."
	}
	return line
}

// rootInstruction asks for the one output this turn really has: text. With an
// internal wake and no Root-owned hold, request_approval and resolve_hold are
// rejected at apply; the service delivers the text to the operator.
func (f preapplyFacts) rootInstruction(protected bool) string {
	text := fmt.Sprintf("Pinned facts at escalation: the app rejected the native result of a one-time PO correction for this task (job %s, class %s) before apply; nothing was applied or replayed and the correction will not run again automatically; native effects remain uncertain. Uncertain-work review available now: %s. PO workspace fenced by this job: %s. The operator has a short factual notice and the facts are in the project room. ", f.job, f.class, yesNo(f.reviewAvailable), f.fenceFact())
	text += "Write a short operator-facing report as text. The app delivers your text to the operator as your message and appends the facts it recomputes at delivery. Cover: what happened; which existing agents could collect any missing evidence about the uncertain effects (the appointed PO, or its registered workers through the PO); and which disjoint work outside this uncertain item can continue given the fence. Ask no question and leave review availability and options to the service facts at delivery. You have no authority to replay the rejected result or to release or deny the uncertain item. Return text only, with no actions or attachments: no Root-owned hold exists for this item, so request_approval and resolve_hold are rejected here. Do not dispatch or plan replacement work for this item."
	if protected {
		text += " The operator has any private task details; do not infer, reconstruct or disclose them."
	}
	return text
}

// wakeRootForPreapplyCorrection follows escalatePOHold's Root task_blocked
// mechanics with a service-authored source, and binds that source to this
// escalation for report delivery. A current-row or runtime conflict leaves
// the operator notice as the only escalation and reports false.
func (s *Service) wakeRootForPreapplyCorrection(tx *sql.Tx, j job, facts preapplyFacts, protected bool) (bool, error) {
	if _, err := tx.Exec(`SAVEPOINT correction_preapply_root`); err != nil {
		return false, err
	}
	err := func() error {
		source := newID()
		if err := addMessage(tx, source, "service", root, "system", facts.rootText(), j.Project, j.Task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)`, correctionPreapplyRootKey(j.ID), source, j.Project); err != nil {
			return err
		}
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.enqueue(tx, manager, j.Project, j.Task, source, "task_blocked", facts.rootInstruction(protected))
	}()
	woken := err == nil
	if err != nil && (errors.Is(err, errConflict) || errors.Is(err, errWorkflow)) {
		if _, e := tx.Exec(`ROLLBACK TO correction_preapply_root`); e != nil {
			return false, e
		}
		err = nil
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`RELEASE correction_preapply_root`)
	return woken, err
}

func correctionPreapplyRootBinding(tx *sql.Tx, source, project string) (string, error) {
	var key string
	err := tx.QueryRow(`SELECT event_key FROM workflow_notices WHERE message_id=? AND project_id=? AND substr(event_key,1,?)=?`,
		source, project, len(correctionPreapplyRootPrefix), correctionPreapplyRootPrefix).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// deliverPreapplyCorrectionReport handles a text-only result of the Root
// task_blocked turn bound to a pre-apply correction escalation. It reports
// whether the turn is bound; only a bound turn's text is delivered, once per
// correction job, to the Root–operator conversation as Root's message with a
// service facts line recomputed now. Empty text delivers nothing.
func (s *Service) deliverPreapplyCorrectionReport(tx *sql.Tx, a agent, j job, result runtimeapi.Result, files []attachmentData) (bool, error) {
	key, err := correctionPreapplyRootBinding(tx, j.Source, j.Project)
	if err != nil {
		return false, err
	}
	if key == "" && !j.Request.CorrectionPreapplyReport {
		return false, nil
	}
	if key == "" || !j.Request.CorrectionPreapplyReport || a.ID != root || j.Kind != "task_blocked" ||
		j.Request.LocalHoldSupervisor || len(result.Actions) != 0 || len(result.Attachments) != 0 || len(files) != 0 {
		return true, fmt.Errorf("%w: correction report must be a bound text-only Root result", errWorkflow)
	}
	correction := strings.TrimPrefix(key, correctionPreapplyRootPrefix)
	if strings.TrimSpace(result.Text) == "" {
		return true, nil
	}
	// Delivery happens only while this Root turn is being applied, and once.
	var applying bool
	var delivered int
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? AND status IN ('submitted','running')),(SELECT count(*) FROM workflow_notices WHERE event_key=?)`, j.ID, correctionPreapplyReportKey(correction)).Scan(&applying, &delivered); err != nil || !applying || delivered != 0 {
		return true, err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, correction))
	if err != nil {
		return true, err
	}
	var diagnostic string
	if err = tx.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, correction).Scan(&diagnostic); err != nil {
		return true, err
	}
	facts, err := s.preapplyCorrectionFacts(tx, raw.job, preApplyRejections[diagnostic])
	if err != nil {
		return true, err
	}
	id, err := outputMessage(tx, a, operator, j, strings.TrimSpace(result.Text)+"\n\n"+facts.deliveryLine(), nil)
	if err != nil {
		return true, err
	}
	_, err = tx.Exec(`INSERT INTO workflow_notices(event_key,message_id,project_id) VALUES(?,?,?)`, correctionPreapplyReportKey(correction), id, j.Project)
	return true, err
}
