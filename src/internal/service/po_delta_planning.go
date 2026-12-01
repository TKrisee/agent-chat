package service

import (
	"database/sql"
	"fmt"
	"sort"

	"agentchat/src/internal/runtimeapi"
)

// Snapshot only this parent's current rows. Omitted rows never imply authority.
func offerDeltaPlanStatus(tx *sql.Tx, req *runtimeapi.Request, source string) error {
	if !req.InitialProjectPlan || (req.Kind != "po_continue" && req.Kind != "po_followup") || req.IsolatedDirectAssignment || req.IndependentParentOutcome || req.IndependentPOContinuationIsolation || req.IndependentReviewIsolation {
		return nil
	}
	var eligible bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id WHERE t.id=? AND t.project_id=? AND p.po_id=? AND t.status='assigned' AND NOT EXISTS(SELECT 1 FROM po_replan_assignments r WHERE r.task_id=t.id) AND NOT EXISTS(SELECT 1 FROM po_replan_parent_wakes w WHERE w.source_id=?))`, req.TaskID, req.ProjectID, req.AgentID, source).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	type saved struct {
		plan, key, status, child, childStatus, hash string
		index                                       int
		payload                                     []byte
	}
	rows, err := querySlice(tx, `SELECT j.id,r.item_key,r.status,COALESCE(r.child_task_id,''),COALESCE(c.status,''),r.action_sha256,r.source_index,j.result
 FROM po_assignment_plans p JOIN jobs j ON j.id=p.job_id AND j.status='completed' AND `+admittedPlanDiagnostic+`
 JOIN po_assignment_plan_rows r ON r.plan_job_id=p.job_id LEFT JOIN tasks c ON c.id=r.child_task_id
 WHERE p.parent_task_id=? AND p.project_id=? AND j.agent_id=? AND r.item_key<>'' ORDER BY j.rowid DESC,r.ordinal DESC LIMIT 513`, func(rows *sql.Rows) (saved, error) {
		var v saved
		err := rows.Scan(&v.plan, &v.key, &v.status, &v.child, &v.childStatus, &v.hash, &v.index, &v.payload)
		return v, err
	}, req.TaskID, req.ProjectID, req.AgentID)
	if err != nil {
		return err
	}
	if len(rows) == 0 && len(req.ReplanPlanRows) == 0 {
		return nil
	}
	req.DeltaPlanning = true
	if len(rows) > 512 {
		req.CurrentPlanTruncated = true
		rows = rows[:512]
	}
	seen := map[string]bool{}
	lastPlan := ""
	var result runtimeapi.Result
	var valid bool
	for _, v := range rows {
		if v.plan != lastPlan {
			lastPlan = v.plan
			result, err = decodePersistedResult(v.payload)
			valid = err == nil
		}
		if !valid || v.index < 0 || v.index >= len(result.Actions) {
			req.CurrentPlanTruncated = true
			continue
		}
		a := result.Actions[v.index]
		hash, e := planActionFingerprint(a)
		if e != nil {
			return e
		}
		if hash != v.hash || a.Type != "queue_work_item" || a.PlanKey != v.key {
			req.CurrentPlanTruncated = true
			continue
		}
		identity := fmt.Sprintf("plan:%q:%q", v.plan, v.key)
		issue := issueRoleFor(a)
		if issue.source != "" && issue.issue != "" && issue.role != "" {
			identity = fmt.Sprintf("tracked:%q:%q:%q", issue.source, issue.issue, issue.role)
		} else if v.child != "" {
			identity = "child:" + v.child
		}
		if seen[identity] {
			continue
		}
		seen[identity] = true
		req.CurrentPlanRows = append(req.CurrentPlanRows, runtimeapi.CurrentPlanRow{Reference: v.plan + "/" + v.key, Key: v.key, Status: v.status, ChildStatus: v.childStatus, ExternalIssueSource: issue.source, ExternalIssueID: issue.issue, ExternalIssueRole: issue.role})
	}
	priority := func(s string) int {
		switch s {
		case "blocked":
			return 0
		case "pending":
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(req.CurrentPlanRows, func(i, j int) bool {
		return priority(req.CurrentPlanRows[i].Status) < priority(req.CurrentPlanRows[j].Status)
	})
	size := 0
	for i, row := range req.CurrentPlanRows {
		size += len(row.Reference) + len(row.Key) + len(row.Status) + len(row.ChildStatus) + len(row.ExternalIssueSource) + len(row.ExternalIssueID) + len(row.ExternalIssueRole)
		if i >= 64 || size > 16384 {
			req.CurrentPlanRows = req.CurrentPlanRows[:i]
			req.CurrentPlanTruncated = true
			break
		}
	}
	return nil
}
