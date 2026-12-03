package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type assessedProductWork struct {
	reference   string
	fingerprint string
	action      runtimeapi.Action
}

// Use the exact asking job rather than assuming a similar issue or title was
// waiting for this answer. Historical questions without an origin stay manual.
func assessedProductWorkRows(tx *sql.Tx, j job, assessment string) ([]assessedProductWork, string, error) {
	project, po, assignment, eligible, err := poContinuationExcept(tx, j.Task, j.ID)
	if err != nil || !eligible || project != j.Project || po != j.Agent {
		return nil, "", err
	}
	if current, err := projectPlanCurrent(tx, j); err != nil || !current {
		return nil, "", err
	}
	var origin, source, issue string
	var result []byte
	err = tx.QueryRow(`SELECT old.id,w.source,w.issue_id,old.result
   FROM po_product_questions q JOIN po_product_question_origins o ON o.question_id=q.po_message_id
   JOIN jobs answer ON answer.id=q.assessment_job_id AND answer.status='completed' AND COALESCE(answer.diagnostic,'')=''
   JOIN jobs old ON old.id=o.job_id AND old.task_id=q.parent_id AND old.project_id=answer.project_id AND old.agent_id=answer.agent_id
   JOIN messages checked ON checked.id=q.assessment_id AND checked.sender=answer.agent_id AND checked.recipient='root'
     AND checked.role='po' AND checked.task_id=q.parent_id AND checked.project_id=answer.project_id
   JOIN accepted_task_reports r ON r.message_id=q.report_id
   JOIN project_tracked_issue_work w ON w.child_task_id=r.task_id AND w.project_id=answer.project_id
   WHERE answer.id=? AND q.parent_id=? AND answer.project_id=? AND answer.agent_id=? AND q.answer_id IS NOT NULL
     AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=q.parent_id AND h.status='active')
     AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='job' AND x.id IN (old.id,answer.id)) OR (x.kind='task' AND x.id=q.parent_id) OR (x.kind='agent' AND x.id=answer.agent_id))`, assessment, j.Task, project, po).Scan(&origin, &source, &issue, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	old, err := decodePersistedProductPlanResult(result)
	if err != nil {
		return nil, "", nil
	}
	req := runtimeapi.Request{ID: j.ID, Kind: "po_followup", AgentID: po, ProjectID: project, TaskID: j.Task, InitialProjectPlan: true}
	offered, err := reconsiderationRows(tx, req, "")
	if err != nil {
		return nil, "", err
	}
	var rows []assessedProductWork
	budget := parentOutcomeContextMaxBytes
	for _, row := range offered {
		if row.plan != origin || row.ExternalIssueSource != source || row.ExternalIssueID != issue || len(row.UnresolvedPredecessors) != 0 {
			continue
		}
		var index int
		var fingerprint string
		err = tx.QueryRow(`SELECT source_index,action_sha256 FROM po_assignment_plan_rows
   WHERE plan_job_id=? AND ordinal=? AND status='blocked' AND reason=? AND child_task_id IS NULL AND artifact_attempted=0`,
			row.plan, row.ordinal, pendingTrackedProductReason).Scan(&index, &fingerprint)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if index < 0 || index >= len(old.Actions) {
			continue
		}
		action := old.Actions[index]
		// Dependency-heavy plans still need their normal scoped continuation.
		if len(action.DependsOn) != 0 || action.ReuseWorkspaceJob != "" {
			continue
		}
		if err = guardPendingProductDependency(tx, j.Task, action, nil); err != nil {
			if errors.Is(err, errWorkflow) {
				continue
			}
			return nil, "", err
		}
		payload, err := json.Marshal(action)
		if err != nil {
			return nil, "", err
		}
		size := len(payload) + len(row.Reference) + 80
		if size > budget {
			continue
		}
		budget -= size
		rows = append(rows, assessedProductWork{reference: row.Reference, fingerprint: fingerprint, action: action})
	}
	return rows, assignment, nil
}

func (s *Service) wakeAssessedProductPlanning(tx *sql.Tx, j job) error {
	rows, assignment, err := assessedProductWorkRows(tx, j, j.ID)
	if err != nil || len(rows) == 0 {
		return err
	}
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_followups WHERE trigger_id=? AND phase='assigned' AND ordinal=2)`, j.ID).Scan(&exists); err != nil || exists {
		return err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	source := newID()
	const instruction = "The operator's exact product answer was assessed. Consider only the saved work below under the original assignment. If it is now authorized and ready, use its exact plan_predecessor and reproduce the saved work action unchanged; otherwise report progress to Root or take no action. Do not replay old results, change the answer, or propose other work."
	var assessmentText string
	if err = tx.QueryRow(`SELECT m.text FROM po_product_questions q JOIN messages m ON m.id=q.assessment_id WHERE q.assessment_job_id=?`, j.ID).Scan(&assessmentText); err != nil {
		return err
	}
	var body strings.Builder
	body.WriteString(instruction)
	fmt.Fprintf(&body, "\nExact answer assessment, quoted data: %q", snapshotQuote(assessmentText, 2000))
	for _, row := range rows {
		encoded, err := json.Marshal(row.action)
		if err != nil {
			return err
		}
		fmt.Fprintf(&body, "\nSaved plan_predecessor %q and action, quoted data: %s", row.reference, encoded)
	}
	if err = addMessage(tx, source, "service", po.ID, "system", instruction, j.Project, j.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,2,'assigned',?)`, source, j.ID, assignment); err != nil {
		return err
	}
	return s.enqueue(tx, po, j.Project, j.Task, source, "po_followup", body.String())
}

func productPlanningWakeAssessment(tx *sql.Tx, j job) (string, error) {
	if j.Kind != "po_followup" {
		return "", nil
	}
	var assessment string
	err := tx.QueryRow(`SELECT f.trigger_id FROM po_followups f JOIN po_product_questions q ON q.assessment_job_id=f.trigger_id
   WHERE f.source_id=? AND f.ordinal=2 AND f.phase='assigned'`, j.Source).Scan(&assessment)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return assessment, err
}

func validateAssessedProductPlanning(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	assessment, err := productPlanningWakeAssessment(tx, j)
	if err != nil || assessment == "" {
		return err
	}
	if len(files) != 0 || len(result.Attachments) != 0 {
		return workItemPlanning("assessed product follow-up does not accept attachments")
	}
	rows, _, err := assessedProductWorkRows(tx, j, assessment)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, action := range result.Actions {
		if action.Type == "report_progress" {
			continue
		}
		reference := action.PlanPredecessor
		var matched bool
		if action.Type == "queue_work_item" && !seen[reference] {
			action.PlanPredecessor = ""
			fingerprint, e := planActionFingerprint(action)
			if e != nil {
				return e
			}
			for _, row := range rows {
				if row.reference == reference && row.fingerprint == fingerprint {
					matched = true
					break
				}
			}
		}
		if !matched {
			return workItemPlanning("assessed product follow-up may only reconsider the exact offered work")
		}
		seen[reference] = true
	}
	return nil
}
