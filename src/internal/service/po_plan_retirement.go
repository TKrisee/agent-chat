package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// planRowHasLiveDependents fails closed when another nonterminal row still
// names this exact plan key or proposes it as its predecessor.
func planRowHasLiveDependents(tx *sql.Tx, task, project, plan, key string, ordinal int) (bool, error) {
	type candidate struct {
		plan, hash     string
		ordinal, index int
		payload        []byte
	}
	rows, err := querySlice(tx, `SELECT r.plan_job_id,r.ordinal,r.source_index,r.action_sha256,j.result FROM po_assignment_plan_rows r
	 JOIN po_assignment_plans p ON p.job_id=r.plan_job_id AND p.parent_task_id=? AND p.project_id=?
	 JOIN jobs j ON j.id=p.job_id LEFT JOIN tasks child ON child.id=r.child_task_id
	 WHERE (r.status IN ('pending','blocked') OR (r.status='applied' AND r.child_task_id IS NOT NULL AND COALESCE(child.status,'')<>'completed'))
	 AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements x WHERE x.plan_job_id=r.plan_job_id AND x.ordinal=r.ordinal AND x.action_sha256=r.action_sha256)
	 AND NOT EXISTS(SELECT 1 FROM (`+acceptedPlanSupersessions+`) x WHERE x.prior_plan_id=r.plan_job_id AND x.prior_ordinal=r.ordinal)`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.plan, &c.ordinal, &c.index, &c.hash, &c.payload)
		return c, err
	}, task, project)
	if err != nil {
		return false, err
	}
	ref := fmt.Sprintf("%s/%d", plan, ordinal)
	predecessorRef := plan + "/" + key
	for _, row := range rows {
		if row.plan == plan && row.ordinal == ordinal {
			continue
		}
		result, e := decodePersistedResult(row.payload)
		if e != nil || row.index < 0 || row.index >= len(result.Actions) {
			return true, nil
		}
		a := result.Actions[row.index]
		hash, e := planActionFingerprint(a)
		if e != nil {
			return false, e
		}
		if hash != row.hash {
			return true, nil
		}
		if a.Type == "queue_work_item" && ((row.plan == plan && key != "" && slices.Contains(a.DependsOn, key)) || a.PlanPredecessor == ref || (key != "" && a.PlanPredecessor == predecessorRef)) {
			return true, nil
		}
	}
	return false, nil
}

const planReportRejection = "invalid runtime result: assignment plan has unfinished or blocked items"

func untrackedRetirementAction(a runtimeapi.Action) bool {
	return a.Type == "queue_work_item" && a.ExternalIssueSource == "" && a.ExternalIssueID == "" && a.ExternalIssueRole == ""
}

// planRetirementCorrectionCurrent binds a fresh correction to one known
// app-transaction rejection; it does not assert anything about external effects.
func planRetirementCorrectionCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM po_plan_retirement_corrections c WHERE c.source_id=?`, j.Source).Scan(&n)
	if err != nil || n == 0 {
		return false, false, err
	}
	var current bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_plan_retirement_corrections c
	 JOIN tasks t ON t.id=c.task_id AND t.id=? AND t.project_id=? AND t.owner_id=? AND t.status='blocked'
	 JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0
	 JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id
	 JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=a.id AND d.assignment_id=c.assignment_id
	 JOIN task_origins origin ON origin.task_id=t.id AND origin.message_id=d.origin_id
	 JOIN messages original ON original.id=d.origin_id AND original.sender='operator' AND original.recipient='root' AND original.role='operator' AND original.room_id=?
	 JOIN messages request ON request.id=c.source_id AND request.sender='service' AND request.recipient=a.id AND request.role='system' AND request.task_id=t.id AND request.project_id=p.id
	 JOIN jobs failed ON failed.id=c.failed_job_id AND failed.task_id=t.id AND failed.project_id=p.id AND failed.agent_id=a.id AND failed.kind='po_followup' AND failed.status='completed' AND failed.diagnostic=? AND failed.result IS NOT NULL
	 WHERE c.source_id=? AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=c.goal_status AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=c.goal_revision
	 AND d.goal_status=c.goal_status AND d.goal_revision=c.goal_revision
	 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
	 AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status IN ('pending','denied'))
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>? AND other.status IN ('pending','submitted','running','uncertain') AND NOT `+localHoldReadOnlyUncertain+`)
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=a.id AND other.status='uncertain' AND NOT `+localHoldReadOnlyJob+`)
	 AND NOT EXISTS(SELECT 1 FROM po_work_items i JOIN jobs other ON other.task_id=i.child_task_id WHERE i.parent_task_id=t.id AND other.status IN ('submitted','running','uncertain') AND NOT `+localHoldReadOnlyUncertain+`)
	 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>? AND other.rowid>failed.rowid AND NOT `+localHoldReadOnlyUncertain+`)
	 AND NOT EXISTS(SELECT 1 FROM accepted_task_reports r WHERE r.job_id=failed.id)
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id IN (failed.id,d.root_job_id))))`, j.Task, j.Project, j.Agent, directRoom(operator, root), planReportRejection, j.Source, j.ID, j.ID).Scan(&current)
	return true, current, err
}

func (s *Service) reconcilePlanRetirementCorrections(tx *sql.Tx, project string) error {
	type candidate struct {
		failed, task, project, po, assignment, status, revision string
		payload                                                 []byte
	}
	rows, err := querySlice(tx, `SELECT j.id,t.id,p.id,p.po_id,d.assignment_id,d.goal_status,d.goal_revision,j.result FROM jobs j JOIN tasks t ON t.id=j.task_id AND t.status='blocked' JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0 JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=p.po_id WHERE (?='' OR p.id=?) AND j.project_id=p.id AND j.agent_id=p.po_id AND j.kind='po_followup' AND j.status='completed' AND j.diagnostic=? AND j.result IS NOT NULL AND NOT EXISTS(SELECT 1 FROM po_plan_retirement_corrections c WHERE c.failed_job_id=j.id OR c.source_id=j.source_id) ORDER BY j.rowid`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.failed, &c.task, &c.project, &c.po, &c.assignment, &c.status, &c.revision, &c.payload)
		return c, err
	}, project, project, planReportRejection)
	if err != nil {
		return err
	}
	for _, c := range rows {
		result, e := decodePersistedResult(c.payload)
		if e != nil || len(result.Actions) != 1 || result.Actions[0].Type != "report" || len(result.Attachments) != 0 {
			continue
		}
		if _, e = tx.Exec(`SAVEPOINT retirement_candidate`); e != nil {
			return e
		}
		id := newID()
		if e = addMessage(tx, id, "service", c.po, "system", "The earlier report was rejected before app actions committed. Its external effects remain unknown; do not replay it. Review only exact unadmitted plan rows and retire a stale row if appropriate.", c.project, c.task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_plan_retirement_corrections(source_id,task_id,failed_job_id,assignment_id,goal_status,goal_revision) VALUES(?,?,?,?,?,?)`, id, c.task, c.failed, c.assignment, c.status, c.revision); e != nil {
			return e
		}
		j := job{Source: id, Task: c.task, Project: c.project, Agent: c.po}
		_, current, e := planRetirementCorrectionCurrent(tx, j)
		if e != nil {
			return e
		}
		if !current {
			if _, e = tx.Exec(`ROLLBACK TO retirement_candidate`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE retirement_candidate`); e != nil {
				return e
			}
			continue
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,note_id) VALUES(?,?,1,'assigned',?,NULL)`, id, c.failed, c.assignment); e != nil {
			return e
		}
		a, e := getAgent(tx, c.po)
		if e != nil {
			return e
		}
		e = s.enqueue(tx, a, c.project, c.task, id, "po_followup", "The earlier report was rejected before app actions committed. Its external effects are unknown; do not replay it. Assess only the offered exact unadmitted plan rows. Retire a stale row with its exact reference and a reason; report only when the normal complete-scope checks pass. Preserve holds, approvals and uncertainty.")
		if errors.Is(e, errConflict) || errors.Is(e, errWorkflow) || errors.Is(e, errPersistentReservation) {
			if _, e = tx.Exec(`ROLLBACK TO retirement_candidate`); e != nil {
				return e
			}
			if _, e = tx.Exec(`RELEASE retirement_candidate`); e != nil {
				return e
			}
			continue
		}
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`RELEASE retirement_candidate`); e != nil {
			return e
		}
	}
	return nil
}

func (s *Service) applyPlanRetirementCorrection(tx *sql.Tx, j job, a agent, result runtimeapi.Result, files []attachmentData) error {
	bound, current, err := planRetirementCorrectionCurrent(tx, j)
	if err != nil {
		return err
	}
	if !bound || !current || !j.Request.PlanRetirementOnly || a.Role != "po" || len(files) != 0 || len(result.Attachments) != 0 {
		return fmt.Errorf("%w: retirement correction authority changed", errWorkflow)
	}
	retired, reports, progress := 0, 0, 0
	for i, action := range result.Actions {
		switch action.Type {
		case "retire_plan_row":
			if reports != 0 {
				return fmt.Errorf("%w: retirement must precede report", errWorkflow)
			}
			if err = s.retirePlanRow(tx, j, a, action); err != nil {
				return err
			}
			retired++
		case "report":
			reports++
			if reports != 1 || progress != 0 || strings.TrimSpace(result.Text) != "" || i != len(result.Actions)-1 || retired == 0 {
				return fmt.Errorf("%w: correction report requires retirement first", errWorkflow)
			}
		case "report_progress":
			progress++
			if reports != 0 || progress > 1 {
				return fmt.Errorf("%w: progress cannot follow report", errWorkflow)
			}
		default:
			return fmt.Errorf("%w: correction permits only retirement and report", errWorkflow)
		}
	}
	if retired > 0 && reports != 1 {
		return fmt.Errorf("%w: retirement correction requires a final report", errWorkflow)
	}
	if retired == 0 {
		if reports != 0 {
			return fmt.Errorf("%w: correction has no retirement", errWorkflow)
		}
		for _, action := range result.Actions {
			if action.Type == "report_progress" {
				if err = s.reportPOProgress(tx, j, a, action, false, true); err != nil {
					return err
				}
			}
		}
		if strings.TrimSpace(result.Text) != "" {
			return addMessage(tx, newID(), a.ID, a.ID, "po", result.Text, j.Project, j.Task)
		}
		return nil
	}
	res, err := tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=? AND project_id=? AND owner_id=? AND status='blocked'`, j.Task, j.Project, j.Agent)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: correction parent changed", errWorkflow)
	}
	for _, action := range result.Actions {
		if action.Type == "report" {
			if err = s.applyAction(tx, a, j, action); err != nil {
				return err
			}
		}
		if action.Type == "report_progress" {
			if err = s.reportPOProgress(tx, j, a, action, false, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func offerPlanRetirements(tx *sql.Tx, req *runtimeapi.Request) error {
	if req.Role != "po" || req.ProjectID == "" || req.TaskID == "" || req.FastHandoff || req.FastRouting || req.POIntake || req.LocalHoldSupervisor || req.ReportOnly || req.ChildReceiptOnly || req.ChildHoldReview || req.ParentHoldProgressReview || req.IndependentReviewIsolation || req.IndependentPOContinuationIsolation || req.IndependentParentOutcome || req.IsolatedDirectAssignment || req.BacklogPlan != nil || len(req.ReviewBatch) != 0 {
		return nil
	}
	if req.Kind != "assignment" && req.Kind != "po_continue" && req.Kind != "po_followup" {
		return nil
	}
	type candidate struct {
		plan, hash, key, status, reason string
		ordinal, index                  int
		payload                         []byte
	}
	rows, err := querySlice(tx, `SELECT r.plan_job_id,r.ordinal,r.source_index,r.action_sha256,j.result,r.item_key,r.status,r.reason FROM po_assignment_plan_rows r
	 JOIN po_assignment_plans p ON p.job_id=r.plan_job_id JOIN jobs j ON j.id=p.job_id AND j.status='completed' AND `+admittedPlanDiagnostic+`
	 JOIN projects project ON project.id=p.project_id AND project.po_id=? AND project.stopped=0
	 JOIN tasks parent ON parent.id=p.parent_task_id AND parent.project_id=project.id AND parent.owner_id=project.po_id AND parent.status IN ('assigned','blocked')
	 JOIN direct_root_assignments authority ON authority.task_id=parent.id AND authority.project_id=project.id AND authority.po_id=project.po_id
	 JOIN task_origins origin ON origin.task_id=parent.id AND origin.message_id=authority.origin_id
	 WHERE p.parent_task_id=? AND p.project_id=? AND j.agent_id=? AND r.status IN ('pending','blocked') AND r.child_task_id IS NULL AND r.artifact_attempted=0
	 AND authority.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=project.id),'') AND authority.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=project.id),'')
	 AND NOT EXISTS(SELECT 1 FROM po_plan_supersessions x WHERE x.prior_plan_id=r.plan_job_id AND x.prior_ordinal=r.ordinal)
	 AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements x WHERE x.plan_job_id=r.plan_job_id AND x.ordinal=r.ordinal)
	 AND NOT EXISTS(SELECT 1 FROM po_artifact_requests x WHERE x.plan_job_id=r.plan_job_id AND x.item_key=r.item_key)
	 ORDER BY j.rowid,r.ordinal`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.plan, &c.ordinal, &c.index, &c.hash, &c.payload, &c.key, &c.status, &c.reason)
		return c, err
	}, req.AgentID, req.TaskID, req.ProjectID, req.AgentID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		result, e := decodePersistedResult(row.payload)
		if e != nil || row.index < 0 || row.index >= len(result.Actions) {
			continue
		}
		a := result.Actions[row.index]
		hash, e := planActionFingerprint(a)
		if e != nil {
			return e
		}
		if !untrackedRetirementAction(a) || hash != row.hash {
			continue
		}
		dependent, e := planRowHasLiveDependents(tx, req.TaskID, req.ProjectID, row.plan, row.key, row.ordinal)
		if e != nil {
			return e
		}
		if dependent {
			continue
		}
		req.PlanRetirementRows = append(req.PlanRetirementRows, runtimeapi.PlanRetirementRow{Reference: fmt.Sprintf("%s/%d", row.plan, row.ordinal), Title: a.Title, Status: row.status, Reason: row.reason})
	}
	return nil
}

// retirePlanRow records an explicit PO disposition of an exact immutable,
// never-admitted row. It does not change the row or satisfy its dependencies.
func (s *Service) retirePlanRow(tx *sql.Tx, j job, a agent, action runtimeapi.Action) error {
	if a.Role != "po" || j.Task == "" || j.Project == "" || action.Type != "retire_plan_row" || strings.TrimSpace(action.Body) == "" || len(action.Body) > 4096 || (action.Project != "" && action.Project != j.Project) || action.Title != "" || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" || len(action.DependsOn) != 0 || len(action.ReferenceIDs) != 0 || action.Model != "" || action.Provider != "" || action.Effort != "" || action.Category != "" || action.ModelReason != "" || action.ReuseWorkspaceJob != "" || action.CleanWorkspace || action.TechnicalHold || action.PlanKey != "" || action.PlanBlockedReason != "" || action.ExternalIssueSource != "" || action.ExternalIssueID != "" || action.ExternalIssueRole != "" || action.ReplanFromTask != "" {
		return fmt.Errorf("%w: invalid plan row retirement", errWorkflow)
	}
	plan, ordinalText, ok := strings.Cut(action.PlanPredecessor, "/")
	ordinal, err := strconv.Atoi(ordinalText)
	if !ok || !continuationID.MatchString(plan) || err != nil || ordinal < 0 || strconv.Itoa(ordinal) != ordinalText {
		return fmt.Errorf("%w: invalid plan row reference", errWorkflow)
	}
	offered := false
	for _, row := range j.Request.PlanRetirementRows {
		if row.Reference == action.PlanPredecessor {
			offered = true
			break
		}
	}
	if !offered {
		return fmt.Errorf("%w: plan row was not offered", errWorkflow)
	}
	var index int
	var fingerprint, key string
	var payload []byte
	err = tx.QueryRow(`SELECT r.source_index,r.action_sha256,j.result,r.item_key FROM po_assignment_plan_rows r
		JOIN po_assignment_plans p ON p.job_id=r.plan_job_id AND p.parent_task_id=? AND p.project_id=?
		JOIN jobs j ON j.id=p.job_id AND j.task_id=p.parent_task_id AND j.project_id=p.project_id AND j.agent_id=? AND j.status='completed' AND `+admittedPlanDiagnostic+`
		JOIN projects project ON project.id=p.project_id AND project.po_id=? AND project.stopped=0
		JOIN tasks parent ON parent.id=p.parent_task_id AND parent.owner_id=project.po_id AND parent.status IN ('assigned','blocked')
		JOIN direct_root_assignments authority ON authority.task_id=parent.id AND authority.project_id=project.id AND authority.po_id=project.po_id
		JOIN task_origins origin ON origin.task_id=parent.id AND origin.message_id=authority.origin_id
		WHERE r.plan_job_id=? AND r.ordinal=? AND r.status IN ('pending','blocked') AND r.child_task_id IS NULL AND r.artifact_attempted=0
		AND authority.goal_status=COALESCE((SELECT status FROM project_goals WHERE project_id=project.id),'') AND authority.goal_revision=COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=project.id),'')
		AND NOT EXISTS(SELECT 1 FROM po_plan_supersessions x WHERE x.prior_plan_id=r.plan_job_id AND x.prior_ordinal=r.ordinal)
		AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements x WHERE x.plan_job_id=r.plan_job_id AND x.ordinal=r.ordinal)
		AND NOT EXISTS(SELECT 1 FROM po_artifact_requests x WHERE x.plan_job_id=r.plan_job_id AND x.item_key=r.item_key)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=parent.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=parent.id AND ap.status='pending')
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=parent.id AND other.id<>? AND other.status IN ('submitted','running','uncertain') AND NOT `+localHoldReadOnlyUncertain+`)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=parent.id) OR (x.kind='agent' AND x.id=project.po_id) OR (x.kind='job' AND x.id=j.id))`, j.Task, j.Project, a.ID, a.ID, plan, ordinal, j.ID).Scan(&index, &fingerprint, &payload, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: plan row is no longer eligible", errWorkflow)
	}
	if err != nil {
		return err
	}
	result, err := decodePersistedResult(payload)
	if err != nil || index < 0 || index >= len(result.Actions) {
		return fmt.Errorf("%w: original plan row unavailable", errWorkflow)
	}
	original := result.Actions[index]
	hash, err := planActionFingerprint(original)
	if err != nil {
		return err
	}
	if !untrackedRetirementAction(original) || hash != fingerprint {
		return fmt.Errorf("%w: original plan row changed", errWorkflow)
	}
	dependent, err := planRowHasLiveDependents(tx, j.Task, j.Project, plan, key, ordinal)
	if err != nil {
		return err
	}
	if dependent {
		return fmt.Errorf("%w: plan row has unresolved dependents", errWorkflow)
	}
	_, err = tx.Exec(`INSERT INTO po_plan_row_retirements(plan_job_id,ordinal,decision_job_id,reason,action_sha256) VALUES(?,?,?,?,?)`, plan, ordinal, j.ID, strings.TrimSpace(action.Body), fingerprint)
	if err != nil {
		return err
	}
	private, err := poHasPrivateOperatorInput(tx, j, a)
	if err != nil {
		return err
	}
	if !private {
		return s.reportPOProgress(tx, j, a, runtimeapi.Action{Type: "report_progress", Project: j.Project, Body: fmt.Sprintf("Retired unadmitted plan row %q. Reason: %s", original.Title, strings.TrimSpace(action.Body))}, false, true)
	}
	return nil
}
