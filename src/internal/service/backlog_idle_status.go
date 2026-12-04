package service

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// Describe recorded gates without asserting that any affected child can now
// start. These facts supplement the generic queued and blocked task statuses.
func writeBacklogIdleStatus(tx *sql.Tx, out *strings.Builder, project string) error {
	type parentGate struct{ task, owner, callback string }
	parents, err := querySlice(tx, `SELECT b.parent_id,b.po_id,j.id
		FROM backlog_snapshots b JOIN tasks t ON t.id=b.parent_id AND t.status='blocked'
		JOIN jobs j ON j.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=t.id ORDER BY latest.rowid DESC LIMIT 1)
		WHERE b.project_id=? AND b.status='planning' AND j.kind='approval_approved'
		AND j.status='completed' AND j.diagnostic=?
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=b.po_id))
		ORDER BY b.rowid DESC LIMIT 4`, func(rows *sql.Rows) (parentGate, error) {
		var gate parentGate
		err := rows.Scan(&gate.task, &gate.owner, &gate.callback)
		return gate, err
	}, project, rejectedBacklogFollowup)
	if err != nil {
		return err
	}
	for _, gate := range parents {
		fmt.Fprintf(out, "  saved_backlog_parent task=%s owner=%s reason=rejected_approval_followup callback=%s (saved-plan admission requires an assigned parent)\n",
			strconv.Quote(gate.task), strconv.Quote(gate.owner), strconv.Quote(gate.callback))
		if _, available, err := eligibleBacklogApprovalContinuation(tx, gate.task); err != nil {
			return err
		} else if available {
			fmt.Fprintf(out, "  saved_backlog_restore_command=%s (explicit continuation of the existing plan only)\n",
				strconv.Quote("/continue "+gate.task+" "+restoreBacklogApprovalPrefix+gate.callback))
		}
	}

	type workerGate struct {
		parent, po, worker, fence string
		pending                   int
	}
	workers, err := querySlice(tx, `SELECT b.parent_id,b.po_id,queued.agent_id,fence.id,count(DISTINCT queued.id)
		FROM backlog_snapshots b JOIN backlog_bound_children child ON child.snapshot_id=b.id
		JOIN jobs queued ON queued.task_id=child.child_id AND queued.project_id=b.project_id
			AND queued.kind='work' AND queued.status='pending'
		JOIN jobs fence ON fence.agent_id=queued.agent_id AND fence.id<>queued.id
			AND fence.kind='work' AND fence.status='uncertain'
		WHERE b.project_id=? AND b.status='planning'
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (b.parent_id,child.child_id))
			OR (r.kind='agent' AND r.id IN (b.po_id,queued.agent_id)) OR (r.kind='job' AND r.id=queued.id))
		GROUP BY b.parent_id,b.po_id,queued.agent_id,fence.id ORDER BY b.parent_id,queued.agent_id,fence.id LIMIT 8`,
		func(rows *sql.Rows) (workerGate, error) {
			var gate workerGate
			err := rows.Scan(&gate.parent, &gate.po, &gate.worker, &gate.fence, &gate.pending)
			return gate, err
		}, project)
	if err != nil {
		return err
	}
	for _, gate := range workers {
		fmt.Fprintf(out, "  saved_backlog_worker task=%s owner=%s worker=%s queued=%d reason=uncertain_worker_outcome fenced_job=%s\n",
			strconv.Quote(gate.parent), strconv.Quote(gate.po), strconv.Quote(gate.worker), gate.pending, strconv.Quote(gate.fence))
	}
	return nil
}
