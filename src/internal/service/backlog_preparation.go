package service

import (
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func splitSnapshotPreparation(plan *runtimeapi.BacklogPlanInput, actions []runtimeapi.Action) (
	delivery, preparations []runtimeapi.Action, required map[string]bool, err error,
) {
	failure := func() ([]runtimeapi.Action, []runtimeapi.Action, map[string]bool, error) {
		return nil, nil, nil, fmt.Errorf("%w: invalid or overlapping backlog preparation", errWorkflow)
	}
	primaries := make(map[string]runtimeapi.Action, len(plan.Issues))
	prep := make(map[string]runtimeapi.Action)
	issues := make(map[string]runtimeapi.BacklogIssue, len(plan.Issues))
	for _, issue := range plan.Issues {
		issues[issue.ID] = issue
	}
	for _, a := range actions {
		if a.Type != runtimeapi.BacklogPlanPreparationAction {
			delivery = append(delivery, a)
			primaries[a.BacklogIssueID] = a
			continue
		}
		issue, exists := issues[a.BacklogIssueID]
		if !exists || issue.Revision != a.BacklogIssueRevision || issue.StateType == "completed" || issue.StateType == "canceled" ||
			prep[a.BacklogIssueID].Type != "" || !slices.ContainsFunc(plan.Workers, func(w runtimeapi.BacklogWorker) bool { return w.ID == a.Recipient }) ||
			!snapshotPreparationShape(a) {
			return failure()
		}
		preparations = append(preparations, a)
		prep[a.BacklogIssueID] = a
	}
	if len(delivery) != len(plan.Issues) {
		return failure()
	}
	required = make(map[string]bool)
	for _, a := range delivery {
		edge := runtimeapi.BacklogPreparationDependencyPrefix + a.BacklogIssueID
		for _, dep := range a.DependsOn {
			if dep == edge {
				if required[a.BacklogIssueID] || prep[a.BacklogIssueID].Type == "" || a.BacklogDisposition != "ready" {
					return failure()
				}
				required[a.BacklogIssueID] = true
			}
		}
	}
	for id, p := range prep {
		primary, exists := primaries[id]
		if !exists || primary.BacklogDisposition == "no_action" ||
			strings.EqualFold(strings.TrimSpace(primary.Title), strings.TrimSpace(p.Title)) ||
			strings.EqualFold(strings.TrimSpace(primary.Body), strings.TrimSpace(p.Body)) {
			return failure()
		}
	}
	return
}

func snapshotPreparationShape(a runtimeapi.Action) bool {
	if a.BacklogDisposition != "ready" || strings.TrimSpace(a.Title) == "" || len(a.Title) > 200 ||
		strings.TrimSpace(a.Body) == "" || len(a.Body) > 8192 || len(a.DependsOn) > 512 {
		return false
	}
	a.Type, a.Project, a.Title, a.Body, a.Recipient = "", "", "", "", ""
	a.BacklogIssueID, a.BacklogIssueRevision, a.BacklogDisposition = "", "", ""
	a.DependsOn = nil
	return reflect.DeepEqual(a, runtimeapi.Action{})
}

func saveSnapshotPreparations(tx *sql.Tx, snapshot, project string, preparations []runtimeapi.Action, required map[string]bool) error {
	for _, a := range preparations {
		if a.Project != "" && a.Project != project {
			return fmt.Errorf("%w: preparation project changed", errWorkflow)
		}
		result, err := tx.Exec(`INSERT INTO backlog_issue_preparations(snapshot_id,issue_id,revision,worker_id,work_title,brief,required_for_delivery)
   SELECT ?,?,?,worker.id,?,?,? FROM agents worker WHERE worker.id=? AND worker.project_id=? AND worker.role='worker'
   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=worker.id)`,
			snapshot, a.BacklogIssueID, a.BacklogIssueRevision, a.BacklogIssueID+" preparation: "+a.Title, a.Body, required[a.BacklogIssueID], a.Recipient, project)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("%w: preparation worker unavailable", errWorkflow)
		}
		seen := make(map[string]bool, len(a.DependsOn))
		for _, dep := range a.DependsOn {
			if dep == a.BacklogIssueID || seen[dep] || strings.HasPrefix(dep, runtimeapi.BacklogPreparationDependencyPrefix) {
				return fmt.Errorf("%w: invalid preparation start dependency", errWorkflow)
			}
			seen[dep] = true
			if _, err = tx.Exec("INSERT INTO backlog_preparation_dependencies VALUES(?,?,?)", snapshot, a.BacklogIssueID, dep); err != nil {
				return fmt.Errorf("%w: unknown preparation start dependency", errWorkflow)
			}
		}
	}
	return nil
}

func (s *Service) admitSnapshotPreparations(tx *sql.Tx, snapshot, project, parent string, po agent) error {
	type item struct {
		id, revision, worker, title, brief, delivery string
		clean                                        bool
	}
	items, err := querySlice(tx, `SELECT p.issue_id,p.revision,p.worker_id,p.work_title,p.brief,COALESCE(i.child_id,''),EXISTS(SELECT 1 FROM backlog_stall_preparation_rows turn WHERE turn.snapshot_id=p.snapshot_id AND turn.issue_id=p.issue_id)
  FROM backlog_issue_preparations p
  JOIN backlog_snapshot_issues i ON i.snapshot_id=p.snapshot_id AND i.issue_id=p.issue_id AND i.revision=p.revision
  WHERE p.snapshot_id=? AND p.child_id IS NULL AND NOT EXISTS(
   SELECT 1 FROM backlog_preparation_dependencies edge JOIN backlog_snapshot_issues prereq
    ON prereq.snapshot_id=edge.snapshot_id AND prereq.issue_id=edge.prerequisite_id
   LEFT JOIN tasks child ON child.id=prereq.child_id
   WHERE edge.snapshot_id=p.snapshot_id AND edge.issue_id=p.issue_id
   AND NOT (prereq.disposition='no_action' AND prereq.state_type='completed')
   AND (prereq.disposition<>'ready' OR child.id IS NULL OR child.status<>'completed'))
  ORDER BY i.ordinal LIMIT 512`, func(rows *sql.Rows) (item, error) {
		var i item
		err := rows.Scan(&i.id, &i.revision, &i.worker, &i.title, &i.brief, &i.delivery, &i.clean)
		return i, err
	}, snapshot)
	if err != nil {
		return err
	}
	for _, i := range items {
		overlaps, err := backlogIssueOverlaps(tx, snapshot, project, parent, i.id, i.delivery)
		if err != nil {
			return err
		}
		if i.clean {
			allowed, _, err := stalledBacklogPriorWork(tx, project, po.ID, overlaps, i.brief)
			if err != nil {
				return err
			}
			if allowed {
				overlaps = nil
			}
		}
		if len(overlaps) != 0 {
			if _, err = tx.Exec(`UPDATE backlog_issue_preparations SET reason='Existing task references this issue; reconcile it before preparation.' WHERE snapshot_id=? AND issue_id=?`, snapshot, i.id); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.Exec("SAVEPOINT admit_snapshot_preparation"); err != nil {
			return err
		}
		child := newID()
		brief := i.brief
		if i.clean {
			brief += fmt.Sprintf("\n\nSaved issue %s at revision %s. Produce and return the scoped files through normal review. Work only in this clean workspace with inputs already approved for this assignment. Earlier report references do not provide their attachments or access to any held checkout. Report the exact missing input if you cannot complete the slice.", i.id, i.revision)
		}
		err = s.queuePOWorkItem(tx, job{Project: project, Task: parent, Agent: po.ID, Kind: "po_backlog_plan", Request: runtimeapi.Request{CleanWorkspaceSelection: i.clean}}, po,
			runtimeapi.Action{Type: "queue_work_item", Project: project, Recipient: i.worker, Title: i.title, Body: brief, CleanWorkspace: i.clean},
			plannedWorkItem{child: child})
		if err != nil {
			if _, err = tx.Exec("ROLLBACK TO admit_snapshot_preparation"); err != nil {
				return err
			}
			if _, err = tx.Exec("RELEASE admit_snapshot_preparation"); err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE backlog_issue_preparations SET reason='Preparation awaits current worker, workspace or authorization checks.' WHERE snapshot_id=? AND issue_id=?`, snapshot, i.id); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.Exec(`UPDATE backlog_issue_preparations SET child_id=?,reason='' WHERE snapshot_id=? AND issue_id=? AND child_id IS NULL`, child, snapshot, i.id); err != nil {
			return err
		}
		if _, err = tx.Exec("RELEASE admit_snapshot_preparation"); err != nil {
			return err
		}
	}
	return nil
}

type backlogPreparationView struct {
	Title        string   `json:"title"`
	WorkerID     string   `json:"worker_id"`
	ChildID      string   `json:"child_id,omitempty"`
	ChildStatus  string   `json:"child_status,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	ReportID     string   `json:"accepted_report_id,omitempty"`
	Required     bool     `json:"required_for_delivery"`
	Dependencies []string `json:"dependencies"`
}
