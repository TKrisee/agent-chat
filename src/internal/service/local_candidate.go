package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type localCandidateInput struct {
	Project string                   `json:"project_id"`
	Reports []string                 `json:"report_ids"`
	Source  localCandidateSource     `json:"source,omitempty"`
	Rows    []localCandidateRowInput `json:"issue_rows,omitempty"`
}

type localCandidateIntent struct {
	origin, project, po, uncertain, goalStatus, goalRevision string
	rootJob, assignmentJob, workerJob                        string
	reportIDs                                                []string
	sourceBinding, sourceExport, sourceRevision              string
}

const localCandidateColumns = `origin_id,project_id,po_id,uncertain_job_id,goal_status,goal_revision,
	root_job_id,COALESCE(assignment_job_id,''),COALESCE(worker_job_id,''),report_ids,source_binding,source_export,source_revision`

func readLocalCandidateIntent(tx *sql.Tx, origin string) (localCandidateIntent, error) {
	return scanLocalCandidateIntent(tx.QueryRow("SELECT "+localCandidateColumns+" FROM local_candidate_intents WHERE origin_id=?", origin))
}

func scanLocalCandidateIntent(row *sql.Row) (localCandidateIntent, error) {
	var intent localCandidateIntent
	var reports string
	err := row.Scan(&intent.origin, &intent.project, &intent.po, &intent.uncertain, &intent.goalStatus, &intent.goalRevision,
		&intent.rootJob, &intent.assignmentJob, &intent.workerJob, &reports, &intent.sourceBinding, &intent.sourceExport, &intent.sourceRevision)
	if err == nil && reports != "" {
		intent.reportIDs = strings.Split(reports, ",")
	}
	return intent, err
}

func localCandidateIntentCurrent(tx *sql.Tx, in localCandidateIntent) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM projects p
		JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po'
		JOIN jobs uncertain ON uncertain.id=? AND uncertain.agent_id=po.id AND uncertain.project_id=p.id AND uncertain.status='uncertain'
		JOIN persistent_workspace_jobs old ON old.job_id=uncertain.id AND old.project_id=p.id AND old.agent_id=po.id
		JOIN messages origin ON origin.id=? AND origin.sender='operator' AND origin.recipient='root'
		    AND origin.role='operator' AND origin.room_id='dm:operator:root'
		WHERE p.id=? AND p.po_id=? AND p.stopped=0
		 AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=? AND ?<>'paused'
		 AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=?
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='agent' AND x.id=po.id)
			OR (x.kind='job' AND x.id IN (uncertain.id,?))))`,
		in.uncertain, in.origin, in.project, in.po, in.goalStatus, in.goalStatus, in.goalRevision, in.rootJob).Scan(&current)
	return current, err
}

func candidateWorkspaceFence(tx *sql.Tx, project string) (po, uncertain, status, revision, path string, err error) {
	var count int
	err = tx.QueryRow(`SELECT count(*),COALESCE(min(p.po_id),''),COALESCE(min(j.id),''),
			COALESCE(min(goal.status),''),COALESCE(min(rev.revision),''),COALESCE(min(w.path),'')
		 FROM projects p JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
		 JOIN jobs j ON j.agent_id=p.po_id AND j.project_id=p.id AND j.status='uncertain'
		 JOIN persistent_workspace_jobs w ON w.job_id=j.id AND w.project_id=p.id AND w.agent_id=p.po_id
		 LEFT JOIN project_goals goal ON goal.project_id=p.id LEFT JOIN project_goal_revisions rev ON rev.project_id=p.id
		 WHERE p.id=? AND p.stopped=0 AND COALESCE(goal.status,'')<>'paused'
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='agent' AND x.id=p.po_id) OR (x.kind='job' AND x.id=j.id))
		 AND NOT EXISTS(SELECT 1 FROM project_workspace_roots x WHERE x.project_id=p.id)`, project).
		Scan(&count, &po, &uncertain, &status, &revision, &path)
	if err == nil && count != 1 {
		err = fmt.Errorf("%w: there is no single current project-owner workspace fence to isolate from", errConflict)
	}
	return
}

func (s *Service) storeLocalCandidate(ctx context.Context, id, text string, input localCandidateInput) (bool, error) {
	return s.storeLocalCandidateWithProposal(ctx, id, text, input, nil)
}

func (s *Service) storeLocalCandidateWithProposal(ctx context.Context, id, text string, input localCandidateInput, proposal *supplementalIntakeProposal) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if proposal == nil {
		if err := requireUnreservedSupplementalIntake(s.db, id); err != nil {
			return false, err
		}
	}
	if err := validateLocalCandidateRows(input.Rows); err != nil {
		return false, err
	}
	if !projectID.MatchString(input.Project) || (len(input.Reports) == 0 && len(input.Rows) == 0) || len(input.Reports) > 8 || len(text) > 8192 {
		return false, fmt.Errorf("%w: a local candidate requires one project, up to eight accepted reports, and a short brief", errInvalid)
	}
	for i, report := range input.Reports {
		if !clientID.MatchString(report) || slices.Contains(input.Reports[:i], report) {
			return false, fmt.Errorf("%w: use distinct accepted report IDs", errInvalid)
		}
	}
	binding, err := input.Source.binding()
	if err != nil {
		return false, err
	}
	if input.Source.HydrateLFS {
		if err = s.cleanupCandidateSourceOrphans(); err != nil {
			return false, err
		}
		// Serialize large allocations and keep cleanup away from an
		// export until its lifecycle record has been committed.
		s.candidateSourceMu.Lock()
		defer s.candidateSourceMu.Unlock()
		if err = ctx.Err(); err != nil {
			return false, err
		}
		if err = s.cleanupOneCandidateSourceLocked(); err != nil {
			return false, err
		}
	}
	var exported string
	if binding != "" {
		var prior bool
		if err = s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM local_candidate_intents WHERE origin_id=?)", id).Scan(&prior); err != nil {
			return false, err
		}
		if !prior {
			exported, err = s.exportLocalCandidateSource(ctx, input.Source)
			if err != nil {
				if proposal != nil && ctx.Err() == nil && !errors.Is(err, errInvalid) && !errors.Is(err, errConflict) {
					return false, fmt.Errorf("%w: the approved source could not be prepared: %v", errConflict, err)
				}
				return false, err
			}
		}
	}
	created := false
	err = s.write(func(tx *sql.Tx) error {
		if proposal == nil {
			if err := requireUnreservedSupplementalIntake(tx, id); err != nil {
				return err
			}
		}
		saved, err := readLocalCandidateIntent(tx, id)
		if err == nil {
			var priorText string
			if err = tx.QueryRow("SELECT text FROM messages WHERE id=?", id).Scan(&priorText); err != nil {
				return err
			}
			if saved.project != input.Project || priorText != text || !slices.Equal(saved.reportIDs, input.Reports) || saved.sourceBinding != binding {
				return errConflict
			}
			rows, err := localCandidateRows(tx, id)
			if err != nil {
				return err
			}
			previous := make([]localCandidateRowInput, 0, len(rows))
			for _, row := range rows {
				previous = append(previous, row.localCandidateRowInput)
			}
			if !slices.Equal(previous, input.Rows) {
				return errConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var used bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE id=?)", id).Scan(&used); err != nil || used {
			if err != nil {
				return err
			}
			return errConflict
		}
		po, uncertain, status, revision, fencePath, err := candidateWorkspaceFence(tx, input.Project)
		if err != nil {
			return err
		}
		if proposal != nil {
			if uncertain != proposal.fence || fencePath != proposal.fencePath {
				return supplementalIntakeFenceChanged
			}
			if err := supplementalIntakeLaunchCurrent(tx, *proposal, id, input.Project, po, revision); err != nil {
				return err
			}
		}
		if len(input.Reports) != 0 {
			if _, err = candidateReportReferences(tx, input.Project, po, input.Reports); err != nil {
				if errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
					return fmt.Errorf("%w: %v", errConflict, err)
				}
				return err
			}
		}
		if err = addMessage(tx, id, operator, root, "operator", text, "", ""); err != nil {
			return err
		}
		a, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		req := runtimeapi.Request{
			ID: newID(), AgentID: root, Role: "root", Kind: "operator_message", ProjectID: input.Project,
			Workspace: s.workspace("_root"), Model: a.Model, Effort: a.Effort,
			LocalCandidateIntake: true,
			Context:              []runtimeapi.Message{{ID: id, Sender: operator, Role: "operator", Text: text}},
			Instructions:         "The operator authorized this exact local candidate brief and selected its evidence. Delegate it unchanged to the current project owner or return a short explanation if the assignment should defer. Do not start work yourself or request other actions.",
		}
		if err = insertQueuedJob(tx, req, id); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO local_candidate_intents(origin_id,root_job_id,project_id,po_id,uncertain_job_id,goal_status,goal_revision,report_ids,source_binding,source_export,source_revision)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, req.ID, input.Project, po, uncertain, status, revision, strings.Join(input.Reports, ","), binding, exported, input.Source.Revision)
		if err == nil && input.Source.HydrateLFS {
			err = storeCandidateSourceManifest(tx, id, exported)
		}
		if err == nil {
			err = recordLocalCandidateRows(tx, localCandidateIntent{origin: id, project: input.Project, po: po}, input.Rows)
		}
		if err == nil {
			req.Instructions, err = s.localCandidateSourceOffer(tx, localCandidateIntent{origin: id, sourceExport: exported, sourceRevision: input.Source.Revision})
			if err != nil {
				return err
			}
			payload, encodeErr := json.Marshal(req)
			if encodeErr != nil {
				return encodeErr
			}
			_, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", payload, req.ID)
		}

		if err == nil && proposal != nil {
			_, err = tx.Exec(`UPDATE supplemental_intake_proposals SET status='launched',reason='' WHERE approval_id=? AND intake_id=? AND status='ready'`, proposal.approval, id)
		}
		created = err == nil
		return err
	})
	if exported != "" && (!created || err != nil) {
		_ = discardLocalCandidateExport(exported)
	}
	if err == nil && created {
		s.signal()
	}
	return created, err
}

func (s *Service) applyLocalCandidateRoot(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	in, err := readLocalCandidateIntent(tx, j.Source)
	if err != nil {
		return err
	}
	current, err := localCandidateIntentCurrent(tx, in)
	if err != nil {
		return err
	}
	if !current || j.ID != in.rootJob || j.Kind != "operator_message" || j.Agent != root || j.Project != in.project || j.Task != "" ||
		in.assignmentJob != "" || len(files) != 0 || len(result.Attachments) != 0 || len(result.Actions) > 1 {
		return workItemPlanning("local candidate authority changed or Root returned other actions")
	}
	if len(result.Actions) == 0 {
		if _, err = tx.Exec("UPDATE local_candidate_issue_rows SET disposition='deferred',reason='Root did not delegate this execution request.' WHERE origin_id=? AND disposition='offered'", in.origin); err != nil {
			return err
		}
		return operatorRootNotice(tx, in.project, "", strings.TrimSpace(result.Text))
	}
	action := result.Actions[0]
	if action.Type != "delegate" || action.Project != in.project || action.Recipient != "" ||
		strings.TrimSpace(action.Title) == "" || len(action.Title) > 250 {
		return workItemPlanning("local candidate must use one same-project delegation")
	}
	want := runtimeapi.Action{Type: "delegate", Project: action.Project, Recipient: action.Recipient, Title: action.Title, Body: action.Body, DependsOn: action.DependsOn, ReferenceIDs: action.ReferenceIDs}
	if len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 || !reflect.DeepEqual(action, want) {
		return workItemPlanning("local candidate delegation cannot add authority or inputs")
	}
	if err = tx.QueryRow(`SELECT text FROM messages WHERE id=?`, in.origin).Scan(&action.Body); err != nil {
		return err
	}
	a, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	return s.rootAssignment(tx, a, j, action)
}

func (s *Service) bindLocalCandidateAssignment(tx *sql.Tx, rootJob job, project, task, po, assignment string) error {
	in, err := readLocalCandidateIntent(tx, rootJob.Source)
	if err != nil {
		return err
	}
	if in.rootJob != rootJob.ID || in.project != project || in.po != po {
		return errConflict
	}
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE source_id=? AND task_id=? AND kind='assignment' AND status='pending'", assignment, task))
	if err != nil {
		return err
	}
	if err = raw.decodeRequest(); err != nil {
		return err
	}
	j := raw.job
	_, current, err := directRootAssignmentValid(tx, j)
	if err != nil {
		return err
	}
	if !current {
		return errConflict
	}
	var oldPath, workspaceRoot, brief, operatorText string
	err = tx.QueryRow(`SELECT old.path,p.path,m.text,original.text FROM persistent_workspace_jobs old
		JOIN persistent_workspace_jobs new ON new.job_id=? AND new.path=old.path AND new.agent_id=old.agent_id AND new.project_id=old.project_id
		JOIN persistent_project_workspaces p ON p.project_id=old.project_id JOIN messages m ON m.id=?
		JOIN messages original ON original.id=? AND original.text=m.text
		WHERE old.job_id=? AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=new.job_id)
		 AND NOT EXISTS(SELECT 1 FROM jobs u JOIN persistent_workspace_jobs w ON w.job_id=u.id AND w.project_id=old.project_id
			AND w.agent_id=old.agent_id AND w.path=old.path WHERE u.status='uncertain' AND u.id<>old.job_id)`,
		j.ID, assignment, in.origin, in.uncertain).Scan(&oldPath, &workspaceRoot, &brief, &operatorText)
	if err != nil {
		return err
	}
	rows, err := localCandidateRows(tx, in.origin)
	if err != nil {
		return err
	}
	offer := ""
	references := []string{}
	if len(in.reportIDs) != 0 {
		if len(rows) == 0 {
			references, offer, err = candidateReportEvidence(tx, project, po, in.reportIDs)
		} else {
			references, offer, err = supplementalCandidateReferences(tx, j, in.reportIDs)
		}
		if err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(rows))
	var offeredKeys []string
	for _, row := range rows {
		keys = append(keys, row.key)
		if row.disposition == "offered" {
			offeredKeys = append(offeredKeys, row.key)
		}
		offer += fmt.Sprintf("\nIssue %s at %s, plan_key=%s, status=%s. Title=%s. Authorized scope=%s",
			snapshotQuote(row.Issue, 128), snapshotQuote(row.Revision, 128), row.key, row.disposition, snapshotQuote(row.Title, 250), snapshotQuote(row.Brief, 4096))
	}
	workers, err := querySlice(tx, `SELECT id,name FROM agents a WHERE project_id=? AND role='worker'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='agent' AND x.id=a.id)
		AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.agent_id=a.id AND u.status='uncertain')
		AND NOT EXISTS(SELECT 1 FROM one_shot_workers w WHERE w.agent_id=a.id)
		ORDER BY id LIMIT 65`, func(r *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := r.Scan(&m.ID, &m.Text)
		m.Sender, m.Role = "service", "system"
		return m, err
	}, project)
	if err != nil {
		return err
	}
	if len(workers) == 0 || len(workers) > 64 {
		return workItemPlanning("local candidate has no bounded eligible worker roster")
	}
	req := runtimeapi.Request{
		ID: j.ID, AgentID: po, Role: "po", Kind: "assignment", ProjectID: project, TaskID: task,
		Workspace: filepath.Join(workspaceRoot, "clean", j.ID), Model: j.Request.Model, Effort: j.Request.Effort,
		Provider: j.Request.Provider, ProviderID: j.Request.ProviderID, ProviderPort: j.Request.ProviderPort,
		IsolatedDirectAssignment: true, IsolatedOperatorIntake: true, LocalCandidateReportIDs: slices.Clone(in.reportIDs), LocalCandidateIssueKeys: keys,
		ActionReferenceIDs: references, ActionPlanKeys: offeredKeys, ActionOffersPinned: true,
		Context: append([]runtimeapi.Message{
			{ID: assignment, Sender: root, Role: "root", Text: brief},
			{ID: in.origin, Sender: operator, Role: "operator", Text: operatorText},
			{ID: in.uncertain, Sender: "service", Role: "system", Text: "The earlier workspace remains fenced and is not an input."},
		}, workers...),
		Instructions: "Evaluate the exact local candidate using the original brief and admitted evidence. The service supplies any new writable workspace. Do not run tools, retry earlier effects, publish, push, deploy, change external tickets or use earlier workspaces. If the required immutable inputs are absent, return text only and identify what is missing.",
	}
	if len(keys) != 0 {
		req.Instructions = "Assess every offered immutable supplemental row independently. Skip and explain conflicts or rows that cannot safely be assigned. Use clean local workspaces only. Do not start work yourself, replay effects or expand the supplied scope."
	}
	contract, ok := runtimeapi.NativeActionContract(req)
	if !ok {
		return workItemPlanning("the isolated candidate assignment has no native action contract")
	}
	req.Instructions += "\n\n" + contract.Guidance() + "\n" + offer

	custody, err := s.localCandidateSourceOffer(tx, in)
	if err != nil {
		return err
	}
	req.Instructions += "\n\nApp-owned source custody: " + custody

	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO isolated_direct_assignments(job_id,uncertain_job_id,old_workspace_path,project_id,po_id,task_id,source_id) VALUES(?,?,?,?,?,?,?)`,
		j.ID, in.uncertain, oldPath, project, po, task, assignment); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE local_candidate_intents SET assignment_job_id=? WHERE origin_id=? AND assignment_job_id IS NULL", j.ID, in.origin); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM attachment_alias_first_claim WHERE job_id=?", j.ID); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM persistent_workspace_jobs WHERE job_id=?", j.ID); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)", j.ID, project, po, req.Workspace, "pending:"+newID()); err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", data, j.ID)
	return err
}

func localCandidateAssignmentValid(tx *sql.Tx, j job) (bool, bool, error) {
	if bound, current, err := validSupplementalReoffer(tx, j); bound || err != nil {
		return bound, current, err
	}

	in, err := scanLocalCandidateIntent(tx.QueryRow("SELECT "+localCandidateColumns+" FROM local_candidate_intents WHERE assignment_job_id=?", j.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return len(j.Request.LocalCandidateReportIDs) != 0, false, nil
	}
	if err != nil {
		return true, false, err
	}
	valid, err := localCandidateIntentCurrent(tx, in)
	if err != nil || !valid || j.Project != in.project || j.Agent != in.po || !j.Request.IsolatedOperatorIntake ||
		!j.Request.IsolatedDirectAssignment || !slices.Equal(j.Request.LocalCandidateReportIDs, in.reportIDs) {
		return true, false, err
	}
	_, valid, err = directRootAssignmentValid(tx, j)
	if err != nil || !valid {
		return true, false, err
	}
	var clean bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments d
		JOIN persistent_workspace_jobs old ON old.job_id=d.uncertain_job_id AND old.path=d.old_workspace_path
		JOIN clean_workspace_jobs c ON c.job_id=d.job_id AND c.path=? AND c.path<>old.path AND c.blocked=0
		WHERE d.job_id=? AND d.task_id=? AND d.source_id=? AND d.project_id=? AND d.po_id=? AND d.uncertain_job_id=? AND d.blocked=0)`,
		j.Request.Workspace, j.ID, j.Task, j.Source, in.project, in.po, in.uncertain).Scan(&clean)
	if err != nil || !clean {
		return true, false, err
	}
	rows, err := localCandidateRows(tx, in.origin)
	if err != nil {
		return true, false, err
	}
	var keys []string
	for _, row := range rows {
		keys = append(keys, row.key)
	}
	if !slices.Equal(keys, j.Request.LocalCandidateIssueKeys) {
		return true, false, nil
	}
	if len(keys) != 0 {
		ok, err := supplementalCandidateGrantCurrent(tx, in)
		return true, ok, err
	}

	_, err = candidateReportReferences(tx, in.project, in.po, in.reportIDs)
	if errors.Is(err, errConflict) || errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
		return true, false, nil
	}
	return true, err == nil, err
}

func (s *Service) applyLocalCandidateAssignment(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if bound, err := s.applySupplementalReoffer(tx, j, result, files); bound || err != nil {
		return err
	}

	_, valid, err := localCandidateAssignmentValid(tx, j)
	if err != nil {
		return err
	}
	if !valid || len(files) != 0 || !runtimeapi.ValidIsolatedIntakeResult(j.Request, result) {
		return workItemPlanning("local candidate no longer has the pinned reports, worker selection, or current scope")
	}
	in, err := scanLocalCandidateIntent(tx.QueryRow("SELECT "+localCandidateColumns+" FROM local_candidate_intents WHERE assignment_job_id=?", j.ID))
	if err != nil {
		return err
	}
	if len(j.Request.LocalCandidateIssueKeys) != 0 {
		return s.applySupplementalCandidateRows(tx, j, in, result)
	}
	if len(result.Actions) == 0 {
		return operatorRootNotice(tx, j.Project, j.Task, localCandidateDeclineText(result.Text))
	}
	if in.workerJob != "" {
		return errConflict
	}
	a := result.Actions[0]
	if len(j.Request.Context) < 4 {
		return workItemPlanning("candidate worker selection has no pinned roster")
	}
	var offered bool
	for _, m := range j.Request.Context[3:] {
		if m.ID == a.Recipient {
			offered = true
			break
		}
	}
	allowed, err := candidateReportReferences(tx, j.Project, j.Agent, in.reportIDs)
	if err != nil {
		return err
	}
	if !offered || len(a.ReferenceIDs) == 0 {
		return workItemPlanning("choose one offered worker and their exact authorized report files")
	}
	for i, ref := range a.ReferenceIDs {
		if !slices.Contains(allowed, ref) || slices.Contains(a.ReferenceIDs[:i], ref) {
			return workItemPlanning("candidate worker input must be an exact distinct file from the operator's selected reports")
		}
	}
	var title, brief string
	err = tx.QueryRow(`SELECT t.title,m.text FROM tasks t JOIN messages m ON m.id=? AND m.task_id=t.id AND m.project_id=t.project_id
		WHERE t.id=? AND m.role='root' AND m.sender='root' AND m.recipient=?`, j.Source, j.Task, j.Agent).Scan(&title, &brief)
	if err != nil {
		return err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	jobID, err := s.queueLocalCandidateWorker(tx, j, in, po, a.Recipient, title, brief, a.ReferenceIDs, nil, "", "")
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE local_candidate_intents SET worker_job_id=? WHERE assignment_job_id=? AND worker_job_id IS NULL", jobID, j.ID)
	return err
}

func (s *Service) queueLocalCandidateWorker(tx *sql.Tx, j job, in localCandidateIntent, po agent, recipient, title, brief string, refs, prerequisites []string, tracker, issue string) (string, error) {
	child := newID()
	action := runtimeapi.Action{Type: "queue_work_item", Project: j.Project, Recipient: recipient, Title: title,
		Body: brief, CleanWorkspace: true, ReferenceIDs: refs, ExternalIssueSource: tracker, ExternalIssueID: issue}
	j.Request.CleanWorkspaceSelection = true
	if err := s.queuePOWorkItem(tx, j, po, action, plannedWorkItem{child: child, prerequisites: prerequisites}); err != nil {
		return "", err
	}
	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE task_id=? AND kind='work' AND status='pending'", child))
	if err != nil {
		return "", err
	}
	if err = raw.decodeRequest(); err != nil {
		return "", err
	}
	req := raw.job.Request
	if err = tx.QueryRow("SELECT path FROM clean_workspace_jobs WHERE job_id=? AND project_id=? AND agent_id=? AND blocked=0", req.ID, j.Project, recipient).Scan(&req.Workspace); err != nil {
		return "", err
	}
	var pinned []runtimeapi.Message
	for _, message := range req.Context {
		if message.ID == raw.job.Source && message.Sender == po.ID && message.Role == "po" && message.GroupRecipient == "" {
			pinned = append(pinned, message)
		}
	}
	if len(pinned) != 1 {
		return "", workItemPlanning("the exact candidate assignment message could not be pinned")
	}
	req.Context = pinned
	req.LocalCandidateWork = true
	req.LocalCandidateSourceRoot, req.LocalCandidateSourceRevision = in.sourceExport, in.sourceRevision
	req.Instructions = "Build an isolated review candidate in the assigned writable workspace with the staged inputs only. Preserve originals. Do not publish, push, deploy, update trackers, contact external services or use previous workspaces. Return only a bounded report and actual new artifacts from this workspace. If required source or tooling is unavailable, state that accurately. Do not claim a build or test without running it here.\n\nAuthorized brief:\n" + brief
	if tracker != "" {
		req.Instructions = "Work only on the exact authorized issue in this local checkout. Follow any narrower instruction in the authenticated operator brief. Use only staged inputs and your own writable workspace. Do not publish, push, deploy, alter tracker records, use desktop tools or network access, or reuse another workspace. Return the actual result and any new files; distinguish work completed from any unrun build or missing prerequisite.\n\n" + brief
	}
	if in.sourceExport != "" {
		req.Instructions += "\n\nRead-only source export at " + in.sourceExport + " is pinned to commit " + in.sourceRevision + ". Copy only needed tracked files into your writable workspace."
	}
	data, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec("UPDATE jobs SET request=? WHERE id=? AND status='pending'", data, req.ID); err != nil {
		return "", err
	}
	if issue != "" {
		if _, err = tx.Exec("INSERT INTO project_tracked_issues(project_id,source,issue_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", j.Project, tracker, issue); err != nil {
			return "", err
		}
		if _, err = tx.Exec("INSERT INTO project_tracked_issue_work(project_id,source,issue_id,work_role,child_task_id) VALUES(?,?,?,'supplemental-local',?)", j.Project, tracker, issue, child); err != nil {
			return "", err
		}
	}
	return req.ID, nil
}

func localCandidateWorkCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	in, err := scanLocalCandidateIntent(tx.QueryRow("SELECT "+localCandidateColumns+" FROM local_candidate_intents WHERE worker_job_id=? OR origin_id=(SELECT origin_id FROM local_candidate_issue_rows WHERE worker_job_id=? AND disposition='assigned')", j.ID, j.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return j.Request.LocalCandidateWork, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if !j.Request.LocalCandidateWork || j.Kind != "work" || j.Project != in.project ||
		j.Request.LocalCandidateSourceRoot != in.sourceExport || j.Request.LocalCandidateSourceRevision != in.sourceRevision {
		return true, false, nil
	}
	var fingerprint string
	err = tx.QueryRow(`SELECT reoffer.source_fingerprint FROM supplemental_reoffers reoffer JOIN local_candidate_issue_rows row ON row.row_key=reoffer.row_key WHERE row.worker_job_id=?`, j.ID).Scan(&fingerprint)
	if err == nil {
		current, e := supplementalReofferSourceDigest(in.sourceExport)
		if e != nil || current != fingerprint {
			return true, false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return true, false, err
	}

	raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''", in.assignmentJob))
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if err = raw.decodeRequest(); err != nil {
		return true, false, err
	}
	_, valid, err := localCandidateAssignmentValid(tx, raw.job)
	if err != nil || !valid {
		return true, false, err
	}
	var ready bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id
		JOIN messages input ON input.id=? AND input.task_id=child.id AND input.project_id=child.project_id
		 AND input.sender=? AND input.recipient=child.owner_id AND input.role='po'
		JOIN clean_workspace_jobs c ON c.job_id=? AND c.project_id=child.project_id AND c.agent_id=child.owner_id
		  AND c.path=? AND c.path<>? AND c.blocked=0
		WHERE i.parent_task_id=? AND child.id=? AND child.project_id=? AND child.owner_id=? AND child.status IN ('queued','running')
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=child.id)
		  OR (x.kind='agent' AND x.id=child.owner_id) OR (x.kind='job' AND x.id=c.job_id)))`,
		j.Source, in.po, j.ID, j.Request.Workspace, raw.Request.Workspace, raw.Task, j.Task, j.Project, j.Agent).Scan(&ready)
	if err != nil || !ready || in.workerJob == j.ID {
		return true, ready, err
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_candidate_issue_rows row
	  JOIN project_tracked_issue_work claim ON claim.project_id=? AND claim.source=row.tracker_source
	   AND claim.issue_id=row.issue_id AND claim.child_task_id=? AND claim.work_role='supplemental-local'
	  WHERE row.origin_id=? AND row.worker_job_id=? AND row.disposition='assigned'
	   AND NOT EXISTS(SELECT 1 FROM project_tracked_issue_work other WHERE other.project_id=claim.project_id
	    AND upper(other.issue_id)=upper(row.issue_id) AND other.child_task_id<>claim.child_task_id)
	   AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues issue JOIN backlog_snapshots snap ON snap.id=issue.snapshot_id
	    WHERE snap.project_id=claim.project_id AND snap.status='planning' AND upper(issue.issue_id)=upper(row.issue_id) AND issue.disposition<>'no_action'
	     AND NOT EXISTS(SELECT 1 FROM project_team_retired retire WHERE retire.kind='task' AND retire.id=snap.parent_id)))`,
		j.Project, j.Task, in.origin, j.ID).Scan(&ready)

	return true, ready, err
}

func (s *Service) listLocalCandidateReports(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project_id")
	if !projectID.MatchString(project) {
		httpFailure(w, errInvalid)
		return
	}
	tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		httpFailure(w, err)
		return
	}
	defer tx.Rollback()
	var po string
	err = tx.QueryRow("SELECT po_id FROM projects WHERE id=? AND stopped=0", project).Scan(&po)
	if errors.Is(err, sql.ErrNoRows) {
		httpFailure(w, errAbsent)
		return
	}
	if err != nil {
		httpFailure(w, err)
		return
	}
	type row struct{ id, title string }
	reports, err := querySlice(tx, `SELECT a.message_id,t.title FROM accepted_task_reports a
		JOIN tasks t ON t.id=a.task_id AND t.project_id=? AND t.owner_id=? AND t.status='completed'
		JOIN messages m ON m.id=a.message_id ORDER BY m.seq DESC LIMIT 100`, func(r *sql.Rows) (row, error) {
		var report row
		err := r.Scan(&report.id, &report.title)
		return report, err
	}, project, po)
	if err != nil {
		httpFailure(w, err)
		return
	}
	var text strings.Builder
	for _, report := range reports {
		if _, err := candidateReportReferences(tx, project, po, []string{report.id}); err != nil {
			if errors.Is(err, errConflict) || errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
				continue
			}
			httpFailure(w, err)
			return
		}
		title := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(report.title)
		fmt.Fprintf(&text, "%s\t%s\n", report.id, title)
	}
	w.Header().Set("Content-Type", "text/tab-separated-values; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(text.String()))
}
