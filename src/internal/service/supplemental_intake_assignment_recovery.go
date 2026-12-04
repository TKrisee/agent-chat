package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"agentchat/src/internal/runtimeapi"
)

const legacySupplementalThreeRowSchema = "1a1d65e238af7111bf3a88d4bb1e381189914804f065c1c52e7f20c3f0e099d0"

type supplementalPreapplyRejection string

const (
	supplementalWrongProject  supplementalPreapplyRejection = "action_contract_project_mismatch"
	supplementalUnknownWorker supplementalPreapplyRejection = "action_contract_worker_unoffered"
)

func (rejection supplementalPreapplyRejection) diagnostic() string {
	switch rejection {
	case supplementalWrongProject:
		return "Native output named a different project than the pinned supplemental intake; no action was applied."
	case supplementalUnknownWorker:
		return "Native output named a worker outside the offered supplemental intake roster; no action was applied."
	default:
		return ""
	}
}

func supplementalActionRejection(diagnostic string) supplementalPreapplyRejection {
	for _, rejection := range []supplementalPreapplyRejection{supplementalWrongProject, supplementalUnknownWorker} {
		if diagnostic == rejection.diagnostic() {
			return rejection
		}
	}
	return ""
}

type supplementalAssignmentRecovery struct {
	OldJob  string `json:"assignment_job_id"`
	NewJob  string `json:"replacement_job_id"`
	NewTask string `json:"replacement_task_id"`
}

func (s *Service) recoverSupplementalIntakeAssignment(w http.ResponseWriter, r *http.Request) {
	project, approval := r.PathValue("id"), r.PathValue("approval")
	var input struct {
		Job string `json:"assignment_job_id"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	if !projectID.MatchString(project) || !clientID.MatchString(approval) || !clientID.MatchString(input.Job) {
		httpFailure(w, fmt.Errorf("%w: provide the exact project, approval, and failed assignment job", errInvalid))
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	var out supplementalAssignmentRecovery
	reused := false
	err := s.writeCurrentRow("approval", approval, func(tx *sql.Tx) error {
		p, err := scanSupplementalIntake(tx.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE approval_id=? AND project_id=?", approval, project))
		if errors.Is(err, sql.ErrNoRows) {
			return errAbsent
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(`SELECT old_job_id,new_job_id,new_task_id FROM supplemental_intake_assignment_recoveries WHERE approval_id=?`,
			approval).Scan(&out.OldJob, &out.NewJob, &out.NewTask)
		if err == nil {
			if out.OldJob != input.Job {
				return errConflict
			}
			reused = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out, err = s.replaceRejectedSupplementalAssessment(tx, p, input.Job, "")
		return err
	})
	if err != nil {
		switch {
		case errors.Is(err, errWorkflow):
			httpFailure(w, fmt.Errorf("%w: %s", errConflict, err))
		default:
			httpFailure(w, err)
		}
		return
	}
	if reused {
		respond(w, http.StatusOK, out)
		return
	}
	s.signal()
	respond(w, http.StatusAccepted, out)
}

func (s *Service) replaceRejectedSupplementalAssessment(tx *sql.Tx, p supplementalIntakeProposal, failed string, rejection supplementalPreapplyRejection) (supplementalAssignmentRecovery, error) {
	out := supplementalAssignmentRecovery{OldJob: failed}
	if p.status != "launched" {
		return out, workItemPlanning("recovery requires the exact launched approved intake")
	}
	if err := supplementalIntakeAuthority(tx, p); err != nil {
		return out, err
	}
	if err := requireSupplementalIntakeFence(tx, p); err != nil {
		return out, err
	}
	in, err := readLocalCandidateIntent(tx, p.intake)
	if err != nil {
		return out, err
	}
	current, err := localCandidateIntentCurrent(tx, in)
	if err != nil {
		return out, err
	}
	grant, err := supplementalCandidateGrantCurrent(tx, in)
	if err != nil {
		return out, err
	}
	if !current || !grant || in.assignmentJob != failed || in.workerJob != "" || in.project != p.project ||
		in.po != p.po || in.uncertain != p.fence || in.goalRevision != p.revision {
		return out, workItemPlanning("the failed assessment is outside the current frozen intake grant")
	}
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", failed))
	if errors.Is(err, sql.ErrNoRows) {
		return out, errAbsent
	}
	if err != nil {
		return out, err
	}
	if err := raw.decodeRequest(); err != nil {
		return out, err
	}
	old := raw.job
	if !matchesFrozenSupplementalRequest(old, in) {
		return out, workItemPlanning("the failed request did not retain the exact approved supplemental batch")
	}
	diagnostic := "Native output contained an action outside the recorded role; inspect the result before any new run."
	if rejection != "" {
		diagnostic = rejection.diagnostic()
	} else if len(old.Request.LocalCandidateIssueKeys) != 3 {
		return out, workItemPlanning("the legacy recovery requires the exact three-row intake")
	}
	current, err = supplementalAssignmentRejectedBeforeApply(tx, p, old, diagnostic)
	if err != nil {
		return out, err
	}
	if !current {
		return out, workItemPlanning("the failed turn is not the exact isolated assessment rejected before applying any work")
	}
	if rejection != "" {
		current, err = s.rejectedSupplementalActionJournal(old, rejection)
	} else {
		current, err = s.rejectedSupplementalNativeJournal(failed)
	}
	if err != nil {
		return out, err
	}
	if !current {
		return out, workItemPlanning("the exact native schema and unapplied rejection could not be verified")
	}
	owner, err := acceptedFeedbackProvider(tx, p.po)
	if err != nil {
		return out, err
	}
	if !acceptedFeedbackProviderMatches(old.Request, owner) || old.Request.Effort != owner.Effort {
		return out, workItemPlanning("the original model route changed; keep the rejected assessment for inspection")
	}
	custody, err := s.localCandidateSourceOffer(tx, in)
	if err != nil {
		return out, err
	}
	if custody == candidateSourceUnavailable {
		return out, workItemPlanning("the original frozen source export is unavailable")
	}
	return s.createSupplementalAssessmentReplacement(tx, p, in, old, out, rejection)
}

func matchesFrozenSupplementalRequest(j job, in localCandidateIntent) bool {
	req := j.Request
	return j.Kind == "assignment" && j.Status == "uncertain" && j.Project == in.project && j.Agent == in.po &&
		req.ID == j.ID && req.AgentID == j.Agent && req.ProjectID == j.Project && req.TaskID == j.Task &&
		req.Kind == j.Kind && req.Role == "po" && req.IsolatedOperatorIntake && req.IsolatedDirectAssignment &&
		req.Scratch == "" && len(req.LocalCandidateIssueKeys) > 0 && slices.Equal(req.LocalCandidateReportIDs, in.reportIDs) &&
		len(req.Context) >= 4 && req.Context[0].ID == j.Source && req.Context[1].ID == in.origin && req.Context[2].ID == in.uncertain
}

func supplementalAssignmentRejectedBeforeApply(tx *sql.Tx, p supplementalIntakeProposal, old job, diagnostic string) (bool, error) {
	_, bound, err := directRootAssignmentValidAtStatus(tx, old, "blocked")
	if err != nil || !bound {
		return false, err
	}
	frozen, err := p.input()
	if err != nil {
		return false, err
	}
	rows, err := localCandidateRows(tx, p.intake)
	if err != nil || len(rows) != len(frozen.LocalCandidate.Rows) || len(rows) != len(old.Request.LocalCandidateIssueKeys) ||
		frozen.Text != old.Request.Context[1].Text || !slices.Equal(frozen.LocalCandidate.Reports, old.Request.LocalCandidateReportIDs) {
		return false, err
	}
	for i, row := range rows {
		if row.disposition != "offered" || row.workerJob != "" || row.localCandidateRowInput != frozen.LocalCandidate.Rows[i] ||
			row.key != old.Request.LocalCandidateIssueKeys[i] {
			return false, nil
		}
	}
	var proved bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs failed
	 JOIN approvals a ON a.id=? AND a.project_id=failed.project_id AND a.requested_by='root' AND a.status='approved'
	 JOIN local_candidate_intents i ON i.assignment_job_id=failed.id AND i.origin_id=? AND i.worker_job_id IS NULL
	 JOIN local_candidate_batch_grants grant_row ON grant_row.origin_id=i.origin_id AND grant_row.backlog_origin=?
	 JOIN isolated_direct_assignments isolation ON isolation.job_id=failed.id AND isolation.uncertain_job_id=?
	  AND isolation.old_workspace_path=? AND isolation.project_id=failed.project_id AND isolation.po_id=failed.agent_id
	  AND isolation.task_id=failed.task_id AND isolation.source_id=failed.source_id
	 JOIN clean_workspace_jobs clean ON clean.job_id=failed.id AND clean.project_id=failed.project_id
	  AND clean.agent_id=failed.agent_id AND clean.path=? AND clean.path<>isolation.old_workspace_path
	 JOIN job_attempt_timing attempt ON attempt.job_id=failed.id AND attempt.ordinal=1 AND attempt.outcome='uncertain'
	  AND attempt.invoked_at>=attempt.claimed_at AND attempt.returned_at>=attempt.invoked_at AND attempt.settled_at>=attempt.returned_at
	 JOIN messages source ON source.id=failed.source_id AND source.text=? AND source.room_id=?
	 JOIN messages op ON op.id=i.origin_id AND op.text=?
	 WHERE failed.id=? AND failed.status='uncertain' AND failed.result IS NULL
	  AND failed.diagnostic=?
	  AND NOT EXISTS(SELECT 1 FROM job_attempt_timing extra WHERE extra.job_id=failed.id AND extra.ordinal<>1)
	  AND NOT EXISTS(SELECT 1 FROM job_commands command WHERE command.job_id=failed.id)
	  AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=failed.task_id AND other.id<>failed.id)
	  AND NOT EXISTS(SELECT 1 FROM po_work_items child WHERE child.parent_task_id=failed.task_id)
	  AND (SELECT count(*) FROM local_candidate_issue_rows row WHERE row.origin_id=i.origin_id)=?)`,
		p.approval, p.intake, p.grant, p.fence, p.fencePath, old.Request.Workspace, old.Request.Context[0].Text, directRoom(root, old.Agent),
		old.Request.Context[1].Text, old.ID, diagnostic, len(rows)).Scan(&proved)
	return proved, err
}

func (s *Service) rejectedSupplementalNativeJournal(id string) (bool, error) {
	sum := sha256.Sum256([]byte(id))
	dir := filepath.Join(s.dir, "codex", hex.EncodeToString(sum[:]))
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	for _, name := range []string{"complete", "execution", "retryable"} {
		_, err := os.Lstat(filepath.Join(dir, name))
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	for name, size := range map[string]int64{"intent": 64, "validation": 23, "schema.json": 1231} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			return false, err
		}
	}
	out, err := os.Lstat(filepath.Join(dir, "result.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !out.Mode().IsRegular() || out.Size() == 0 || out.Size() > maxAttachment {
		return false, err
	}
	why, err := os.ReadFile(filepath.Join(dir, "validation"))
	if err != nil || string(why) != "role_action_not_allowed" {
		return false, err
	}
	schema, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if err != nil {
		return false, err
	}
	schemaHash := sha256.Sum256(schema)
	return hex.EncodeToString(schemaHash[:]) == legacySupplementalThreeRowSchema, nil
}

func (s *Service) createSupplementalAssessmentReplacement(tx *sql.Tx, p supplementalIntakeProposal, in localCandidateIntent, old job, out supplementalAssignmentRecovery, rejection supplementalPreapplyRejection) (supplementalAssignmentRecovery, error) {
	var workspaceRoot string
	err := tx.QueryRow("SELECT path FROM persistent_project_workspaces WHERE project_id=?", p.project).Scan(&workspaceRoot)
	if err != nil {
		return out, err
	}
	out.NewJob, out.NewTask = newID(), newID()
	source := newID()
	if _, err := tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id)
	 SELECT ?,project_id,title,'assigned',owner_id FROM tasks WHERE id=?`, out.NewTask, old.Task); err != nil {
		return out, err
	}
	if _, err := tx.Exec("INSERT INTO task_origins(task_id,message_id) VALUES(?,?)", out.NewTask, in.origin); err != nil {
		return out, err
	}
	if err := addMessage(tx, source, root, p.po, "root", old.Request.Context[0].Text, p.project, out.NewTask); err != nil {
		return out, err
	}
	if _, err := tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision)
	 SELECT ?,project_id,po_id,root_job_id,origin_id,?,goal_status,goal_revision FROM direct_root_assignments WHERE task_id=?`,
		out.NewTask, source, old.Task); err != nil {
		return out, err
	}
	req := old.Request
	req.ID, req.TaskID, req.Workspace = out.NewJob, out.NewTask, filepath.Join(workspaceRoot, "clean", out.NewJob)
	req.Context = slices.Clone(req.Context)
	req.Context[0].ID = source
	if rejection != "" {
		req.Instructions += "\n\nPrevious assessment: " + rejection.diagnostic() +
			" Follow the current action contract. Reassess every offered row from the original evidence. No prior proposed action is an input."
	} else {
		req.Instructions += "\n\nThis is a fresh assessment of every offered row in the same approved batch. Put the exact current project ID in project on every action. Use current evidence only. Reconsider all offered rows; no prior proposal is an input. Where a real prerequisite or overlapping task prevents work, preserve that boundary and identify it."
	}

	if err := insertQueuedJob(tx, req, source); err != nil {
		return out, err
	}
	if _, err := tx.Exec(`INSERT INTO isolated_direct_assignments(job_id,uncertain_job_id,old_workspace_path,project_id,po_id,task_id,source_id) VALUES(?,?,?,?,?,?,?)`,
		out.NewJob, p.fence, p.fencePath, p.project, p.po, out.NewTask, source); err != nil {
		return out, err
	}
	if _, err := tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`,
		out.NewJob, p.project, p.po, req.Workspace, "pending:"+newID()); err != nil {
		return out, err
	}
	if _, err := tx.Exec("UPDATE local_candidate_intents SET assignment_job_id=? WHERE origin_id=? AND assignment_job_id=?", out.NewJob, p.intake, old.ID); err != nil {
		return out, err
	}
	next := job{ID: out.NewJob, Agent: p.po, Project: p.project, Task: out.NewTask, Source: source, Kind: "assignment", Request: req}
	_, valid, err := localCandidateAssignmentValid(tx, next)
	if err != nil {
		return out, err
	}
	if !valid {
		return out, workItemPlanning("the replacement did not retain the approved intake scope")
	}
	_, err = tx.Exec(`INSERT INTO supplemental_intake_assignment_recoveries(approval_id,old_job_id,new_job_id,new_task_id)
	 VALUES(?,?,?,?)`, p.approval, old.ID, out.NewJob, out.NewTask)
	return out, err
}

// A typed native rejection is emitted only before any result is made
// available for application. Recheck the journal against the recorded request.
func (s *Service) rejectedSupplementalActionJournal(old job, rejection supplementalPreapplyRejection) (bool, error) {
	contract, ok := runtimeapi.NativeActionContract(old.Request)
	if !ok {
		return false, nil
	}
	sum := sha256.Sum256([]byte(old.ID))
	dir := filepath.Join(s.dir, "codex", hex.EncodeToString(sum[:]))
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	for _, name := range []string{"complete", "execution", "retryable"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	schema := contract.OutputSchema()
	for _, check := range []struct{ name, value string }{
		{"validation", string(rejection)},
		{"schema.json", schema},
	} {
		path := filepath.Join(dir, check.name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(check.value)) {
			return false, err
		}
		value, err := os.ReadFile(path)
		if err != nil || string(value) != check.value {
			return false, err
		}
	}
	for _, check := range []struct {
		name     string
		min, max int64
	}{
		{"intent", 64, 64},
		{"result.json", 1, maxAttachment},
	} {
		info, err := os.Lstat(filepath.Join(dir, check.name))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() < check.min || info.Size() > check.max {
			return false, err
		}
	}
	return true, nil
}

// Called in the same disposition transaction that seals a failed attempt.
// Neither the original task nor its earlier fenced checkout is reopened.
func (s *Service) maybeCorrectSupplementalAction(tx *sql.Tx, id string, rejection supplementalPreapplyRejection) (bool, error) {
	p, err := scanSupplementalIntake(tx.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE intake_id IN (SELECT origin_id FROM local_candidate_intents WHERE assignment_job_id=?) AND NOT EXISTS (SELECT 1 FROM supplemental_intake_assignment_recoveries r WHERE r.approval_id=supplemental_intake_proposals.approval_id)", id))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := requireCurrentRow(tx, "approval", p.approval); err != nil {
		if errors.Is(err, errWorkflow) || errors.Is(err, errConflict) || errors.Is(err, errAbsent) {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.Exec("SAVEPOINT supplemental_action_correction"); err != nil {
		return false, err
	}
	out, err := s.replaceRejectedSupplementalAssessment(tx, p, id, rejection)
	if err != nil {
		if _, rollbackErr := tx.Exec("ROLLBACK TO supplemental_action_correction"); rollbackErr != nil {
			return false, rollbackErr
		}
	}
	if _, releaseErr := tx.Exec("RELEASE supplemental_action_correction"); releaseErr != nil {
		return false, releaseErr
	}
	if errors.Is(err, errWorkflow) || errors.Is(err, errConflict) || errors.Is(err, errAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, workflowNotice(tx, p.project, "supplemental-action-corrected:"+id,
		rejection.diagnostic()+" Fresh assessment "+out.NewJob+" will review the same approved rows once.")
}
