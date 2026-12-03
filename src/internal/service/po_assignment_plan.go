package service

import (
	"agentchat/src/internal/runtimeapi"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var invalidPlanRetirementGrouping = fmt.Errorf("%w: assignment plan cannot mix retire_plan_row with staffing and dispatch", errWorkflow)

var planKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_. -]{0,126}[a-zA-Z0-9_.-])?$`)
var issueSourcePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:/-]{0,255}$`)
var issueIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,255}$`)
var issueRolePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,99}$`)

const recoveredEmptyProductionReport = `EXISTS(
    SELECT 1 FROM po_empty_production_corrections c JOIN jobs correction ON correction.source_id=c.source_id
    AND correction.kind='po_followup' AND correction.task_id=j.task_id AND correction.project_id=j.project_id AND correction.agent_id=j.agent_id
    WHERE c.rejected_job_id=j.id AND correction.status='completed' AND COALESCE(correction.diagnostic,'')=''
 )`

const admittedPlanDiagnostic = `(COALESCE(j.diagnostic,'')='' OR ` + recoveredEmptyProductionReport + ` OR EXISTS(
    SELECT 1 FROM po_assignment_plan_recoveries r JOIN po_assignment_plans p ON p.job_id=r.job_id
	WHERE r.job_id=j.id AND r.original_diagnostic=j.diagnostic AND p.parent_task_id=j.task_id AND p.project_id=j.project_id
	AND (r.outcome='admitted' OR (r.outcome='rejected' AND r.reason='invalid runtime result: assignment plan requires unique work row keys'
	AND EXISTS(SELECT 1 FROM po_assignment_plan_row_retries retry WHERE retry.job_id=r.job_id AND retry.first_reason=r.reason AND retry.outcome='admitted')))))`

func hasPlanMetadata(action runtimeapi.Action) bool {
	return action.PlanKey != "" || action.PlanBlockedReason != "" || action.ExternalIssueSource != "" || action.ExternalIssueID != "" || action.ExternalIssueRole != "" || (action.Type == "queue_work_item" && action.PlanPredecessor != "")
}

func isPlanWorkAction(action runtimeapi.Action) bool {
	return action.Type == "queue_work_item" && hasPlanMetadata(action)
}

func isPlanLocalAction(action runtimeapi.Action) bool {
	switch action.Type {
	case "create_worker", "create_one_shot_worker", "queue_work_item", "request_artifact", runtimeapi.PlanDecisionAction:
		return true
	default:
		return isPlanAncillaryAction(action)
	}
}

// Only the existing communication actions can have ancillary effects. Keep
// approval, ownership, task progression, and other authority changes in the
// required plan validation path even when the model mixes them into a plan.
func isPlanAncillaryAction(action runtimeapi.Action) bool {
	switch action.Type {
	case "create_worker", "create_one_shot_worker", "queue_work_item", "request_artifact", runtimeapi.PlanDecisionAction,
		"create_project", "delegate", "fast_delegate", "stop_project", "resume_project", "set_project_goal", "set_project_goal_status",
		"request_approval", "resolve_hold", "hold_task", "handoff_evidence", "investigate_hold", "answer_po_decision", "propose_work",
		"queue_worker", "accept_result", "report", "request_root_decision", "retire_plan_row":
		return false
	default:
		return true
	}
}

func projectPlanOffered(tx *sql.Tx, req runtimeapi.Request) (bool, error) {
	if req.Role != "po" || (!req.ReferenceSelection && !req.IsolatedDirectAssignment) || req.FastHandoff || req.ReportOnly || req.ChildReceiptOnly || req.ChildHoldReview || req.ParentHoldProgressReview {
		return false, nil
	}
	if req.IsolatedDirectAssignment {
		var marked bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_direct_assignments WHERE job_id=? AND project_id=? AND po_id=? AND blocked=0)`, req.ID, req.ProjectID, req.AgentID).Scan(&marked); err != nil || !marked {
			return false, err
		}
	}
	switch req.Kind {
	case "assignment", "po_continue", "po_followup":
	default:
		return false, nil
	}
	var available bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_root_assignments WHERE task_id=? AND project_id=? AND po_id=?)`, req.TaskID, req.ProjectID, req.AgentID).Scan(&available)
	return available, err
}

// The plan inherits the original direct assignment rather than deriving new
// authority from a title, a tracker tag, or a service-generated planning wake.
func projectPlanCurrent(tx *sql.Tx, j job) (bool, error) {
	return projectPlanCurrentAtStatus(tx, j, "assigned")
}

func projectPlanCurrentAtStatus(tx *sql.Tx, j job, taskStatus string) (bool, error) {
	var assignment rawJob
	err := tx.QueryRow(`SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.request
		FROM direct_root_assignments d JOIN jobs j ON j.source_id=d.assignment_id AND j.task_id=d.task_id AND j.agent_id=d.po_id AND j.kind='assignment'
		WHERE d.task_id=? AND d.project_id=? AND d.po_id=?
		AND (j.id=? OR (j.status='completed' AND (`+admittedPlanDiagnostic+` OR EXISTS(
            SELECT 1 FROM po_empty_production_corrections c JOIN jobs correction ON correction.source_id=c.source_id
            AND correction.kind='po_followup' AND correction.task_id=j.task_id AND correction.project_id=j.project_id AND correction.agent_id=j.agent_id
            WHERE c.rejected_job_id=j.id AND correction.id=?))))`, j.Task, j.Project, j.Agent, j.ID, j.ID).
		Scan(&assignment.ID, &assignment.Agent, &assignment.Project, &assignment.Task, &assignment.Source, &assignment.Kind, &assignment.request)
	if errors.Is(err, sql.ErrNoRows) {
		if taskStatus == "assigned" {
			return isolatedIntakeReviewParent(tx, j)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = assignment.decodeRequest(); err != nil {
		return false, err
	}
	bound, current, err := directRootAssignmentValidAtStatus(tx, assignment.job, taskStatus)
	return bound && current, err
}

type trackedIssueRole struct{ source, issue, role string }

type indexedPlanAction struct {
	index       int
	action      runtimeapi.Action
	key, reason string
}

func planActionFingerprint(action runtimeapi.Action) (string, error) {
	payload, err := json.Marshal(action)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

func issueRoleFor(action runtimeapi.Action) trackedIssueRole {
	return trackedIssueRole{action.ExternalIssueSource, action.ExternalIssueID, action.ExternalIssueRole}
}

// Validate authority-changing actions before applying anything. Individual
// work rows and exact prerequisites are recorded with their own dispositions.
func orderedProjectPlan(tx *sql.Tx, project string, actions []runtimeapi.Action) (ordered, remaining []indexedPlanAction, err error) {
	workerCounts := make(map[string]int)
	keyCounts := make(map[string]int)
	issueCounts := make(map[trackedIssueRole]int)
	var work []indexedPlanAction
	for index, action := range actions {
		entry := indexedPlanAction{index: index, action: action}
		if isPlanAncillaryAction(action) {
			remaining = append(remaining, entry)
			continue
		}
		entry.reason = planRowShapeReason(project, action)
		switch action.Type {
		case "create_worker", "create_one_shot_worker":
			workerCounts[action.Title]++
			ordered = append(ordered, entry)
		case "queue_work_item":
			keyCounts[action.PlanKey]++
			issueCounts[issueRoleFor(action)]++
			work = append(work, entry)
		case "request_artifact", runtimeapi.PlanDecisionAction:
			remaining = append(remaining, entry)
		case "retire_plan_row":
			return nil, nil, invalidPlanRetirementGrouping
		default:
			return nil, nil, fmt.Errorf("%w: assignment plan cannot mix %s with staffing and dispatch", errWorkflow, action.Type)
		}
	}
	for i := range ordered {
		if workerCounts[ordered[i].action.Title] > 1 {
			ordered[i].reason = "Worker name is declared more than once in this plan."
		}
	}
	byKey := make(map[string]int)
	for i := range work {
		entry := &work[i]
		key := entry.action.PlanKey
		issue := issueRoleFor(entry.action)
		switch {
		case !planKeyPattern.MatchString(key):
			entry.reason = "Work row key is missing or invalid."
		case keyCounts[key] > 1:
			entry.reason = "Work row key is ambiguous because it appears more than once."
		default:
			entry.key = key
			byKey[key] = i
			if issue != (trackedIssueRole{}) && (!issueSourcePattern.MatchString(issue.source) || !issueIDPattern.MatchString(issue.issue) || !issueRolePattern.MatchString(issue.role) || issueCounts[issue] > 1) {
				entry.reason = "Tracker source, issue, and role must form a valid, unambiguous identity."
			}
			if entry.reason == "" && workerCounts[entry.action.Recipient] > 1 {
				var exactWorker bool
				err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents a WHERE a.id=? AND a.project_id=? AND a.role='worker'
					AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id))`, entry.action.Recipient, project).Scan(&exactWorker)
				if err != nil {
					return nil, nil, err
				}
				if !exactWorker {
					entry.reason = "Worker name is ambiguous because it has conflicting declarations in this plan."
				}
			}
		}
		if entry.key == "" {
			// This internal locator preserves the row's source index and reason in
			// SQLite without making an invalid or shared key addressable.
			entry.key = fmt.Sprintf("#row-%d", entry.index)
		}
	}
	ordered = orderPlanDependencies(ordered, work, byKey, keyCounts)
	artifactRequests := make(map[string]int)
	decisionRequests := make(map[string]int)
	for _, entry := range remaining {
		if entry.action.Type == "request_artifact" {
			artifactRequests[entry.action.PlanKey]++
		}
		if entry.action.Type == runtimeapi.PlanDecisionAction {
			decisionRequests[entry.action.PlanKey]++
		}
	}
	for i := range remaining {
		entry := &remaining[i]
		if entry.action.Type == runtimeapi.PlanDecisionAction {
			rowIndex, found := byKey[entry.action.PlanKey]
			if !runtimeapi.ValidPlanDecisionAction(project, entry.action) || !found || work[rowIndex].reason != "" ||
				work[rowIndex].action.PlanBlockedReason == "" || decisionRequests[entry.action.PlanKey] > 1 || artifactRequests[entry.action.PlanKey] > 0 {
				entry.reason = "Operator decision requires one unique blocked row, exact choices, and no competing artifact request."
			}
		}
		if entry.action.Type == "request_artifact" {
			rowIndex, found := byKey[entry.action.PlanKey]
			if !found || work[rowIndex].reason != "" || work[rowIndex].action.PlanBlockedReason == "" || artifactRequests[entry.action.PlanKey] > 1 {
				entry.reason = "Artifact request requires one unambiguous work row explicitly waiting for evidence."
			}
		}
	}
	return ordered, remaining, nil
}

func planRowShapeReason(project string, a runtimeapi.Action) string {
	if a.Project != "" && a.Project != project {
		return "Plan row uses a different project."
	}
	if len(a.Title) > 250 || len(a.Body) > 64*1024 || a.PlanBlockedReason != strings.TrimSpace(a.PlanBlockedReason) || len(a.PlanBlockedReason) > 64*1024 {
		return "Plan row contains oversized or malformed fields."
	}
	if a.Task != "" || (a.Type != "request_artifact" && a.ReplyTo != "") || a.BacklogIssueID != "" || a.BacklogIssueRevision != "" || a.BacklogDisposition != "" {
		return "Plan row includes fields outside its scope."
	}
	switch a.Type {
	case "queue_work_item":
		if a.Model != "" || a.Provider != "" || a.Effort != "" {
			return "Only worker declarations can select a model, provider, or reasoning effort."
		}
	case "create_worker", "create_one_shot_worker":
		if hasPlanMetadata(a) || len(a.DependsOn) != 0 || len(a.ReferenceIDs) != 0 || a.Category != "" || a.ModelReason != "" || a.ReuseWorkspaceJob != "" || a.CleanWorkspace {
			return "Worker declaration includes fields outside its scope."
		}
	case "request_artifact":
		if a.ExternalIssueSource != "" || a.ExternalIssueID != "" || a.ExternalIssueRole != "" || a.PlanBlockedReason != "" ||
			len(a.DependsOn) != 0 || len(a.ReferenceIDs) != 0 || a.Model != "" || a.Provider != "" || a.Effort != "" || a.Category != "" ||
			a.ModelReason != "" || a.ReuseWorkspaceJob != "" || a.CleanWorkspace {
			return "Artifact request includes fields outside its scope."
		}
	}
	return ""
}

func orderPlanDependencies(ordered, work []indexedPlanAction, byKey, keyCounts map[string]int) []indexedPlanAction {
	const visiting, done = 1, 2
	states := make([]int, len(work))
	var visit func(int)
	visit = func(i int) {
		entry := &work[i]
		if states[i] == done {
			return
		}
		if states[i] == visiting {
			entry.reason = "Cyclic work prerequisites cannot be scheduled."
			return
		}
		states[i] = visiting
		if entry.reason == "" {
			seen := make(map[string]bool)
			for _, key := range entry.action.DependsOn {
				target, found := byKey[key]
				switch {
				case !planKeyPattern.MatchString(key):
					entry.reason = "A prerequisite row key is missing or invalid."
				case keyCounts[key] > 1:
					entry.reason = fmt.Sprintf("Prerequisite row key %q is ambiguous.", key)
				case !found:
					entry.reason = fmt.Sprintf("Prerequisite row key %q does not exist in this plan.", key)
				case seen[key]:
					entry.reason = fmt.Sprintf("Prerequisite row key %q appears more than once.", key)
				default:
					seen[key] = true
					visit(target)
					if entry.reason == "" && work[target].reason != "" {
						entry.reason = fmt.Sprintf("Prerequisite row %q cannot be scheduled.", key)
					}
				}
				if entry.reason != "" {
					break
				}
			}
		}
		ordered = append(ordered, *entry)
		states[i] = done
	}
	for i := range work {
		visit(i)
	}
	return ordered
}

func (s *Service) saveProjectPlan(tx *sql.Tx, j job, po agent, actions []runtimeapi.Action) (bool, []runtimeapi.Action, error) {
	if !slices.ContainsFunc(actions, hasPlanMetadata) && !(j.Request.IsolatedDirectAssignment && slices.ContainsFunc(actions, func(a runtimeapi.Action) bool { return a.Type == "queue_work_item" })) {
		return false, actions, nil
	}
	for _, action := range actions {
		if isPlanLocalAction(action) {
			continue
		}
		if hasPlanMetadata(action) && action.Type != "queue_work_item" && action.Type != "request_artifact" {
			return false, nil, fmt.Errorf("%w: plan metadata belongs to a work item", errWorkflow)
		}
		if action.Project != "" && action.Project != j.Project {
			return false, nil, fmt.Errorf("%w: assignment plan action uses a different project", errWorkflow)
		}
	}
	offered, err := projectPlanOffered(tx, j.Request)
	if err != nil {
		return false, nil, err
	}
	if !j.Request.InitialProjectPlan || !offered || j.Agent != po.ID || j.Request.ID != j.ID || j.Project != j.Request.ProjectID || j.Task != j.Request.TaskID || j.Agent != j.Request.AgentID || j.Kind != j.Request.Kind {
		return false, nil, fmt.Errorf("%w: assignment plan is unavailable for this turn", errWorkflow)
	}
	current, err := projectPlanCurrent(tx, j)
	if err != nil {
		return false, nil, err
	}
	if !current {
		return false, nil, fmt.Errorf("%w: assignment plan authority changed", errWorkflow)
	}
	ordered, remaining, err := orderedProjectPlan(tx, j.Project, actions)
	if err != nil {
		return false, nil, err
	}
	if _, err = tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,?)`, j.ID, j.Task, j.Project); err != nil {
		return false, nil, err
	}
	for i, row := range ordered {
		action := row.action
		if !j.Request.IsolatedDirectAssignment && row.reason == "" && action.ExternalIssueSource != "" && action.PlanPredecessor == "" {
			if _, err = tx.Exec(`INSERT INTO project_tracked_issues(project_id,source,issue_id) VALUES(?,?,?) ON CONFLICT DO NOTHING`, j.Project, action.ExternalIssueSource, action.ExternalIssueID); err != nil {
				return false, nil, err
			}
		}
		fingerprint, e := planActionFingerprint(action)
		if e != nil {
			return false, nil, e
		}
		status := "pending"
		if row.reason != "" {
			status = "blocked"
		}
		if _, err = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status,reason) VALUES(?,?,?,?,?,?,?)`, j.ID, i, row.key, row.index, fingerprint, status, row.reason); err != nil {
			return false, nil, err
		}
	}
	if err = s.admitProjectPlan(tx, j, po, actions); err != nil {
		return false, nil, err
	}
	for _, entry := range remaining {
		switch {
		case entry.reason != "":
			err = recordPlanCommunication(tx, j.ID, entry, "rejected", entry.reason)
		case entry.action.Type == "request_artifact":
			err = s.applyPlanArtifactRequest(tx, j, po, entry)
		case entry.action.Type == runtimeapi.PlanDecisionAction:
			err = s.applyPlanDecisionIntent(tx, j, entry)
		default:
			err = s.applyPlanAncillaryAction(tx, j, po, entry)
		}
		if err != nil {
			return false, nil, err
		}
	}
	return true, nil, nil
}

func (s *Service) applyPlanAncillaryAction(tx *sql.Tx, j job, po agent, entry indexedPlanAction) error {
	if _, err := tx.Exec(`SAVEPOINT assignment_plan_communication`); err != nil {
		return err
	}
	action := entry.action
	var actionErr error
	switch action.Type {
	case "post_group", "report_progress":
		if actionErr = validateRoutinePOCommunication(action); actionErr == nil {
			actionErr = s.applyPlanCommunication(tx, j, po, action)
		}
	default:
		actionErr = fmt.Errorf("%w: unsupported ancillary action", errWorkflow)
	}
	status, reason := "applied", ""
	if actionErr != nil {
		if !errors.Is(actionErr, errWorkflow) {
			return actionErr
		}
		if _, err := tx.Exec(`ROLLBACK TO assignment_plan_communication`); err != nil {
			return err
		}
		status, reason = "rejected", actionErr.Error()
	}
	if err := recordPlanCommunication(tx, j.ID, entry, status, reason); err != nil {
		return err
	}
	_, err := tx.Exec(`RELEASE assignment_plan_communication`)
	return err
}

func validateRoutinePOCommunication(action runtimeapi.Action) error {
	if hasPlanMetadata(action) || action.Task != "" || action.Model != "" || action.Provider != "" || action.Effort != "" ||
		action.Category != "" || action.ModelReason != "" || action.CleanWorkspace || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 ||
		action.BacklogIssueID != "" || action.BacklogIssueRevision != "" || action.BacklogDisposition != "" || action.ReuseWorkspaceJob != "" {
		return fmt.Errorf("%w: communication includes fields outside its scope", errWorkflow)
	}
	if len(action.Title) > 250 || len(action.Body) > 64*1024 {
		return fmt.Errorf("%w: action title or body exceeds limits", errWorkflow)
	}
	return nil
}

func recordPlanCommunication(tx *sql.Tx, plan string, entry indexedPlanAction, status, reason string) error {
	_, err := tx.Exec(`INSERT INTO po_assignment_plan_communications(plan_job_id,source_index,action_type,status,reason) VALUES(?,?,?,?,?)`, plan, entry.index, entry.action.Type, status, reason)
	return err
}

func (s *Service) applyPlanCommunication(tx *sql.Tx, j job, po agent, action runtimeapi.Action) error {
	if action.Type == "post_group" && action.Project == j.Project {
		protected, err := poHasPrivateOperatorInput(tx, j, po)
		if err != nil {
			return err
		}
		if protected {
			return fmt.Errorf("%w: plan with private operator input cannot post to the group", errWorkflow)
		}
		if action.ReplyTo != "" {
			err = checkReplyParent(tx, action.ReplyTo, "", j.Project)
			if errors.Is(err, errAbsent) {
				return fmt.Errorf("%w: group reply target is outside this project room", errWorkflow)
			}
			if err != nil {
				return err
			}
		}
	}
	return s.applyAction(tx, po, j, action)
}

func (s *Service) applyPlanArtifactRequest(tx *sql.Tx, j job, po agent, entry indexedPlanAction) error {
	action := entry.action
	if _, err := tx.Exec(`SAVEPOINT assignment_plan_artifact`); err != nil {
		return err
	}
	status, reason := "applied", ""
	if err := s.applyAssignmentArtifactRequest(tx, j, po, action); err != nil {
		if !errors.Is(err, errWorkflow) {
			return err
		}
		if _, rollbackErr := tx.Exec(`ROLLBACK TO assignment_plan_artifact`); rollbackErr != nil {
			return rollbackErr
		}
		if _, updateErr := tx.Exec(`UPDATE po_assignment_plan_rows SET reason=? WHERE plan_job_id=? AND item_key=? AND status='blocked'`, err.Error(), j.ID, action.PlanKey); updateErr != nil {
			return updateErr
		}
		status, reason = "rejected", err.Error()
	}
	if _, err := tx.Exec(`RELEASE assignment_plan_artifact`); err != nil {
		return err
	}
	return recordPlanCommunication(tx, j.ID, entry, status, reason)
}

const unsettledProjectPlanRow = `(r.status='pending' OR (r.status='blocked' AND r.artifact_attempted=0 AND EXISTS(
	SELECT 1 FROM po_artifact_requests a WHERE a.plan_job_id=r.plan_job_id AND a.item_key=r.item_key AND a.replacement_attachment_id IS NOT NULL)))
	AND NOT EXISTS(SELECT 1 FROM po_plan_supersessions x WHERE x.prior_plan_id=r.plan_job_id AND x.prior_ordinal=r.ordinal)
	AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=r.plan_job_id AND retired.ordinal=r.ordinal AND retired.action_sha256=r.action_sha256)`

func (s *Service) admitProjectPlan(tx *sql.Tx, j job, po agent, actions []runtimeapi.Action) error {
	type item struct {
		ordinal, sourceIndex     int
		key, status, fingerprint string
	}
	rows, err := querySlice(tx, `SELECT r.ordinal,r.status,r.item_key,r.source_index,r.action_sha256 FROM po_assignment_plan_rows r WHERE r.plan_job_id=? AND `+unsettledProjectPlanRow+` ORDER BY r.ordinal`, func(r *sql.Rows) (item, error) {
		var row item
		err := r.Scan(&row.ordinal, &row.status, &row.key, &row.sourceIndex, &row.fingerprint)
		return row, err
	}, j.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.sourceIndex < 0 || row.sourceIndex >= len(actions) {
			return fmt.Errorf("%w: saved assignment plan action index changed", errWorkflow)
		}
		action := actions[row.sourceIndex]
		fingerprint, fingerprintErr := planActionFingerprint(action)
		if fingerprintErr != nil {
			return fingerprintErr
		}
		if action.PlanKey != row.key || fingerprint != row.fingerprint {
			return fmt.Errorf("%w: saved assignment plan action changed", errWorkflow)
		}
		confirmed := false
		if action.PlanBlockedReason != "" && row.status == "pending" {
			var ready bool
			action, confirmed, ready, err = approvedPlanRowAction(tx, j, row.ordinal, row.fingerprint, action)
			if err != nil {
				return err
			}
			if !ready {
				continue
			}
		}
		var artifact string
		if action.PlanBlockedReason != "" || row.status == "blocked" {
			artifact, err = verifiedPlanArtifact(tx, j, action.PlanKey, "")
			if err != nil {
				return err
			}
			if row.status == "blocked" && artifact == "" {
				continue
			}
		}
		if _, err = tx.Exec(`SAVEPOINT assignment_plan_item`); err != nil {
			return err
		}
		status, child, reason, itemErr := s.admitProjectPlanRow(tx, j, po, row.ordinal, action, artifact, actions)
		if itemErr != nil {
			if !errors.Is(itemErr, errWorkflow) {
				return itemErr
			}
			if _, err = tx.Exec(`ROLLBACK TO assignment_plan_item`); err != nil {
				return err
			}
			status, child, reason = "blocked", "", itemErr.Error()
		}
		if confirmed {
			if status == "applied" {
				reason = "Admitted with the exact operator decision."
			} else {
				status = "pending"
			}
		}
		if _, err = tx.Exec(`UPDATE po_assignment_plan_rows SET status=?,child_task_id=?,reason=?,artifact_attempted=CASE WHEN ?<>'' AND ?<>'pending' THEN 1 ELSE artifact_attempted END WHERE plan_job_id=? AND ordinal=?`, status, nullIfEmpty(child), reason, artifact, status, j.ID, row.ordinal); err != nil {
			return err
		}
		if _, err = tx.Exec(`RELEASE assignment_plan_item`); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) admitProjectPlanRow(tx *sql.Tx, j job, po agent, ordinal int, action runtimeapi.Action, artifact string, actions []runtimeapi.Action) (status, child, reason string, err error) {
	if action.Type != "queue_work_item" {
		return "applied", "", "", s.staffProjectPlanRow(tx, j, po, action)
	}
	if action.PlanBlockedReason != "" && artifact == "" {
		return "blocked", "", action.PlanBlockedReason, nil
	}
	issue := issueRoleFor(action)
	var predecessor reconsiderationRow
	if action.PlanPredecessor != "" {
		predecessor, err = exactReconsideration(tx, j.Request, action, actions)
		if err != nil {
			return "", "", "", err
		}
	}
	var priorJob string
	var priorOrdinal int
	if j.Request.IsolatedDirectAssignment {
		fingerprint, e := planActionFingerprint(action)
		if e != nil {
			return "", "", "", e
		}
		offered := false
		for _, pinned := range j.Request.IsolatedReadyActions {
			pinnedHash, e := planActionFingerprint(pinned)
			if e != nil {
				return "", "", "", e
			}
			if pinnedHash == fingerprint {
				offered = true
				break
			}
		}
		if !offered {
			return "blocked", "", "Work was not in the exact isolated ready-row snapshot.", nil
		}
		priorJob, priorOrdinal, e = isolatedReadyPlanRow(tx, j, action)
		if e != nil {
			return "", "", "", e
		}
		if priorJob == "" {
			return "blocked", "", "No unique previously authorized ready row matches this exact work.", nil
		}
	}
	if j.Request.IsolatedDirectAssignment && (action.Task != "" || action.ReplyTo != "" || action.Model != "" || action.Provider != "" || action.Effort != "" || action.Category != "" || action.ModelReason != "" || action.ReuseWorkspaceJob != "" || action.CleanWorkspace || len(action.ReferenceIDs) != 0) {
		return "", "", "", workItemPlanning("invalid isolated work scope")
	}
	if allowed, e := isolatedIssueAllowed(tx, j, issue.source, issue.issue, ""); e != nil {
		return "", "", "", e
	} else if !allowed {
		return "blocked", "", "Unresolved earlier scope or missing exact tracker identity; no work started.", nil
	}
	oldSnapshotJob, err := savedScopeOriginalJob(tx, j, action)
	if err != nil {
		return "", "", "", err
	}
	if issue != (trackedIssueRole{}) {
		err = tx.QueryRow(`SELECT child_task_id FROM project_tracked_issue_work WHERE project_id=? AND source=? AND issue_id=? AND work_role=?`, j.Project, issue.source, issue.issue, issue.role).Scan(&child)
		if err == nil {
			return "applied", child, "Existing tracked role assignment retained.", linkSavedScope(tx, j, action, oldSnapshotJob, child, false)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", "", "", err
		}
	}
	var prerequisites []string
	for _, key := range action.DependsOn {
		var dependencyStatus, taskID, taskStatus string
		err = tx.QueryRow(effectivePlanDependency, j.ID, key).
			Scan(&dependencyStatus, &taskID, &taskStatus)
		if err != nil {
			return "", "", "", err
		}
		if dependencyStatus == "blocked" || taskStatus == "blocked" {
			return "pending", "", "Required work is blocked: " + key, nil
		}
		if taskStatus != "completed" {
			if artifact != "" {
				return "pending", "", "Replacement received. Awaiting required work: " + key, nil
			}
			return "pending", "", "Awaiting required work: " + key, nil
		}
		prerequisites = append(prerequisites, taskID)
	}
	child = newID()
	if artifact != "" && !slices.Contains(action.ReferenceIDs, artifact) {
		action.ReferenceIDs = append(action.ReferenceIDs, artifact)
	}
	independentReport, err := productIndependenceForPlanRow(tx, j, action, predecessor)
	if err != nil {
		return "", "", "", err
	}
	if err = s.queuePOWorkItem(tx, j, po, action, plannedWorkItem{child: child, prerequisites: prerequisites, artifact: artifact, independentReport: independentReport}); err != nil {
		return "", "", "", err
	}
	if priorJob != "" {
		res, e := tx.Exec(`UPDATE po_assignment_plan_rows SET status='applied',child_task_id=?,reason='Transferred to the current authorized assignment.' WHERE plan_job_id=? AND ordinal=? AND status='pending' AND child_task_id IS NULL AND reason='' AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=po_assignment_plan_rows.plan_job_id AND retired.ordinal=po_assignment_plan_rows.ordinal AND retired.action_sha256=po_assignment_plan_rows.action_sha256)`, child, priorJob, priorOrdinal)
		if e != nil {
			return "", "", "", e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return "", "", "", e
		}
		if n != 1 {
			return "", "", "", workItemPlanning("Previously authorized work changed before admission")
		}
	}
	if issue != (trackedIssueRole{}) {
		if _, err = tx.Exec(`INSERT INTO project_tracked_issue_work(project_id,source,issue_id,work_role,child_task_id) VALUES(?,?,?,?,?)`, j.Project, issue.source, issue.issue, issue.role, child); err != nil {
			return "", "", "", err
		}
	}
	if err = linkSavedScope(tx, j, action, oldSnapshotJob, child, true); err != nil {
		return "", "", "", err
	}
	if predecessor.plan != "" {
		if _, err = tx.Exec(`INSERT INTO po_plan_supersessions(prior_plan_id,prior_ordinal,plan_id,ordinal,child_task_id) VALUES(?,?,?,?,?)`, predecessor.plan, predecessor.ordinal, j.ID, ordinal, child); err != nil {
			return "", "", "", err
		}
	}
	return "applied", child, "", nil
}

// A replacement does not amend the archived model request. Only the exact
// verified replacement for the blocked row can be shared with its new child.
func verifiedPlanArtifact(tx *sql.Tx, j job, itemKey, child string) (string, error) {
	if !j.Request.InitialProjectPlan || !j.Request.ArtifactRecovery {
		return "", nil
	}
	var attachment string
	err := tx.QueryRow(`SELECT a.id FROM po_artifact_requests r
		JOIN po_assignment_plans plan ON plan.job_id=r.plan_job_id AND plan.project_id=r.project_id AND plan.parent_task_id=r.parent_task_id
		JOIN po_assignment_plan_rows row ON row.plan_job_id=r.plan_job_id AND row.item_key=r.item_key
		JOIN projects p ON p.id=r.project_id AND p.po_id=r.po_id AND p.stopped=0
		JOIN tasks parent ON parent.id=r.parent_task_id AND parent.project_id=p.id AND parent.owner_id=p.po_id AND parent.status='assigned'
		JOIN project_goal_revisions rev ON rev.project_id=p.id AND rev.revision=r.goal_revision
		JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
		JOIN messages original ON original.id=r.original_message_id AND original.sender=r.original_sender AND original.recipient=p.po_id
		JOIN messages request ON request.id=r.request_message_id AND request.sender=p.po_id AND request.recipient=original.sender AND request.role='po' AND request.room_id=original.room_id AND request.task_id=parent.id
		JOIN message_replies original_link ON original_link.message_id=request.id AND original_link.parent_id=original.id
		JOIN messages reply ON reply.id=r.replacement_message_id AND reply.sender=original.sender AND reply.recipient=p.po_id AND reply.role=original.role AND reply.room_id=original.room_id AND reply.seq>request.seq
		JOIN message_replies reply_link ON reply_link.message_id=reply.id AND reply_link.parent_id=request.id
		JOIN attachments a ON a.id=r.replacement_attachment_id AND a.message_id=reply.id AND length(a.content)<=?
		JOIN message_attachments link ON link.message_id=reply.id AND link.attachment_id=a.id
		WHERE r.plan_job_id=? AND p.id=? AND parent.id=? AND p.po_id=?
		AND ((?<>'' AND row.item_key=? AND r.admitted_child_task_id IS NULL AND row.artifact_attempted=0)
			OR (?<>'' AND r.admitted_child_task_id=?))
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=parent.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals approval WHERE approval.task_id=parent.id AND approval.status='pending')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='task' AND retired.id IN (parent.id,r.sender_child_task_id)) OR (retired.kind='agent' AND retired.id IN (p.po_id,original.sender)) OR (retired.kind='job' AND retired.id=plan.job_id))
		AND ((original.sender='operator' AND original.role='operator' AND r.sender_child_task_id IS NULL)
			OR (original.role='worker' AND EXISTS(
				SELECT 1 FROM tasks child
				JOIN po_work_items item ON item.child_task_id=child.id AND item.parent_task_id=parent.id
				JOIN agents worker ON worker.id=reply.sender AND worker.role='worker' AND worker.project_id=p.id
				JOIN jobs work ON work.task_id=child.id AND work.kind='work' AND work.agent_id=worker.id AND work.project_id=p.id AND work.status='completed' AND COALESCE(work.diagnostic,'')='' AND work.result IS NOT NULL
				JOIN jobs review ON review.task_id=child.id AND review.source_id=reply.id AND review.kind='review' AND review.agent_id=p.po_id AND review.project_id=p.id AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
				WHERE child.id=r.sender_child_task_id AND child.id=reply.task_id AND child.status='completed' AND child.owner_id=p.po_id AND child.project_id=p.id)))`,
		maxAttachment, j.ID, j.Project, j.Task, j.Agent, itemKey, itemKey, child, child).Scan(&attachment)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return attachment, err
}

func (s *Service) staffProjectPlanRow(tx *sql.Tx, j job, po agent, action runtimeapi.Action) error {
	var role string
	var oneShot bool
	err := tx.QueryRow(`SELECT a.role,EXISTS(SELECT 1 FROM one_shot_workers WHERE agent_id=a.id) FROM agents a WHERE a.project_id=? AND a.name=? AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)`, j.Project, action.Title).Scan(&role, &oneShot)
	if errors.Is(err, sql.ErrNoRows) {
		return s.createProjectWorker(tx, j, po, action)
	}
	if err != nil {
		return err
	}
	if role != "worker" || oneShot || action.Type == "create_one_shot_worker" || action.Recipient != "" || action.Body != "" {
		return workItemPlanning("roster entry does not identify a reusable active worker")
	}
	return nil
}

func (s *Service) reconcileProjectPlans(tx *sql.Tx, project string) error {
	jobs, err := querySlice(tx, `SELECT `+jobColumns+` FROM jobs j
		WHERE (?='' OR j.project_id=?) AND j.status='completed' AND `+admittedPlanDiagnostic+`
		AND EXISTS(SELECT 1 FROM po_assignment_plans plan WHERE plan.job_id=j.id AND plan.parent_task_id=j.task_id AND plan.project_id=j.project_id)
		AND EXISTS(SELECT 1 FROM po_assignment_plan_rows r WHERE r.plan_job_id=j.id AND `+unsettledProjectPlanRow+`)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='job' AND r.id=j.id) OR (r.kind='task' AND r.id=j.task_id) OR (r.kind='agent' AND r.id=j.agent_id))
		ORDER BY j.rowid`, func(r *sql.Rows) (rawJob, error) { return scanJob(r) }, project, project)
	if err != nil {
		return err
	}
	for _, row := range jobs {
		if err = row.decodeRequest(); err != nil {
			return err
		}
		j := row.job
		current, e := projectPlanCurrent(tx, j)
		if e != nil {
			return e
		}
		if !current {
			continue
		}
		po, e := getAgent(tx, j.Agent)
		if e != nil {
			return e
		}
		var payload []byte
		if e = tx.QueryRow(`SELECT j.result FROM jobs j WHERE j.id=? AND j.status='completed' AND `+admittedPlanDiagnostic, j.ID).Scan(&payload); e != nil {
			return e
		}
		result, e := decodePersistedProductPlanResult(payload)
		if e != nil {
			return e
		}
		if e = s.admitProjectPlan(tx, j, po, result.Actions); e != nil {
			return e
		}
	}
	return nil
}
