package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// snapshotClaimFilter is the part of the claimLockedMode filter (queue.go)
// that sits outside pendingClaimPredicate and does not depend on live jobs.
// Live-job conditions are covered by the probe in snapshotWorkCanProgress.
const snapshotClaimFilter = `NOT EXISTS(SELECT 1 FROM po_review_batch_members bm WHERE bm.member_id=j.id)
	AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id)
	AND NOT EXISTS(SELECT 1 FROM isolated_direct_assignments iw WHERE iw.job_id=j.id AND iw.blocked=1)
	AND NOT EXISTS(SELECT 1 FROM independent_review_workspaces iw WHERE iw.job_id=j.id AND iw.blocked=1)
	AND NOT EXISTS(SELECT 1 FROM independent_po_continuation_workspaces iw WHERE iw.job_id=j.id AND iw.blocked=1)
	AND j.kind<>'` + groupMessageKind + `'
	AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.id=j.id AND ` + localHoldReadOnlyJob + `)`

// snapshotStall describes a saved backlog parent on which no work can
// progress now. An exhausted parent has nothing left under it; a fenced one
// still has never-started work that cannot be claimed now.
type snapshotStall struct {
	project, parent, key, text string
	exhausted                  bool
}

type snapshotFollowupOutcome int

const (
	// snapshotContinue: post the existing continue notice.
	snapshotContinue snapshotFollowupOutcome = iota
	// snapshotEscalate: run the restored pre-saved-backlog escalation.
	snapshotEscalate
	// snapshotQuiet: this exhausted state already escalated once.
	snapshotQuiet
)

// snapshotFollowupEnded decides how a rejected or exhausted saved-backlog
// follow-up ends. A fenced parent keeps its status and admissions; it gets one
// scoped wake per fence state and the continue notice.
func (s *Service) snapshotFollowupEnded(tx *sql.Tx, parent, completing string) (snapshotFollowupOutcome, error) {
	progress, stall, err := s.snapshotWorkCanProgress(tx, parent, completing)
	if err != nil || progress {
		return snapshotContinue, err
	}
	first, err := stall.notify(tx)
	switch {
	case err != nil || !stall.exhausted:
		return snapshotContinue, err
	case first:
		return snapshotEscalate, nil
	}
	return snapshotQuiet, nil
}

// snapshotWorkCanProgress reports whether any sealed work of a saved backlog
// parent can still progress without a new decision. Progress is:
// (a) a submitted or running job on a child of the parent, or on the parent
// itself other than the completing job;
// (b) a pending job on a child, on the parent (such as a transfer assessment)
// or on a plan turn of the snapshot that passes the claim predicate once the
// project's live jobs settle;
// (c, d) the same, after the existing backlog reconciliation (ready-issue
// admission, transfer assessment scheduling) and plan-row admission run.
// The probe is rolled back. A parent that is not current (held, pending
// approval, paused goal, stopped project) is already with an owner and is not
// reported here.
func (s *Service) snapshotWorkCanProgress(tx *sql.Tx, parent, completing string) (bool, *snapshotStall, error) {
	var snapshot, project string
	err := tx.QueryRow(`SELECT id,project_id FROM backlog_snapshots WHERE parent_id=? AND status='planning' ORDER BY rowid DESC LIMIT 1`, parent).Scan(&snapshot, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	current, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !current {
		return true, nil, err
	}
	var live bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.status IN ('submitted','running') AND j.id<>?
		AND (j.task_id=? OR j.task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?))
		AND j.kind<>'`+groupMessageKind+`' AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.id=j.id AND `+localHoldReadOnlyJob+`))`,
		completing, parent, parent).Scan(&live); err != nil || live {
		return live, nil, err
	}
	claimable, err := s.snapshotProbeClaimable(tx, snapshot, project, parent, completing)
	if err != nil || claimable {
		return claimable, nil, err
	}
	stall, err := describeSnapshotStall(tx, snapshot, project, parent)
	return false, stall, err
}

func (s *Service) snapshotProbeClaimable(tx *sql.Tx, snapshot, project, parent, completing string) (claimable bool, err error) {
	var enabled bool
	var reserve int
	if err = tx.QueryRow("SELECT enabled,reserve FROM usage_settings WHERE id=1").Scan(&enabled, &reserve); err != nil {
		return false, err
	}
	paused := enabled && s.usageBlocked(reserve)
	if _, err = tx.Exec("SAVEPOINT snapshot_progress_probe"); err != nil {
		return false, err
	}
	defer func() {
		if _, e := tx.Exec("ROLLBACK TO snapshot_progress_probe"); e != nil && err == nil {
			err = e
		}
		if _, e := tx.Exec("RELEASE snapshot_progress_probe"); e != nil && err == nil {
			err = e
		}
	}()
	// Treat the project's live jobs as settled: work queued behind them can
	// still run. Uncertain jobs and other fences stay in place.
	if _, err = tx.Exec(`UPDATE jobs SET status='completed' WHERE project_id=? AND status IN ('submitted','running')`, project); err != nil {
		return false, err
	}
	if err = probeStep(tx, func() error { return s.scheduleBacklogPlan(tx, snapshot) }); err != nil {
		return false, err
	}
	var plans bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_assignment_plans WHERE parent_task_id=? AND project_id=?)`, parent, project).Scan(&plans); err != nil {
		return false, err
	}
	if plans {
		if err = probeStep(tx, func() error { return s.reconcileProjectPlans(tx, project) }); err != nil {
			return false, err
		}
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id<>? AND j.project_id=?
		AND (j.task_id=? OR j.task_id IN (SELECT child_task_id FROM po_work_items WHERE parent_task_id=?)
			OR j.source_id IN (SELECT source_id FROM backlog_plan_turns WHERE snapshot_id=?))
		AND `+snapshotClaimFilter+` AND (`+pendingClaimPredicate+`))`,
		completing, project, parent, parent, snapshot, paused).Scan(&claimable)
	return claimable, err
}

// probeStep runs one reconciliation step; a failed step admits nothing, as it
// would in reconcileAfterCompletion.
func probeStep(tx *sql.Tx, step func() error) error {
	if _, err := tx.Exec("SAVEPOINT snapshot_progress_step"); err != nil {
		return err
	}
	if step() != nil {
		if _, err := tx.Exec("ROLLBACK TO snapshot_progress_step"); err != nil {
			return err
		}
	}
	_, err := tx.Exec("RELEASE snapshot_progress_step")
	return err
}

// snapshotFenceSQL lists the uncertain jobs that fence never-started work of
// worker ?1 (same worker) and, for work without its own workspace, any
// uncertain work in project ?2.
const snapshotFenceSQL = `SELECT COALESCE(group_concat(id),'') FROM (SELECT DISTINCT u.id FROM jobs u
	WHERE u.status='uncertain' AND u.project_id=?2 AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.id=u.id AND ` + localHoldReadOnlyJob + `)
	AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=u.id)
	AND (u.agent_id=?1 OR (u.kind='work' AND NOT EXISTS(SELECT 1 FROM project_workspace_roots r WHERE r.project_id=?2)))
	ORDER BY u.id)`

func describeSnapshotStall(tx *sql.Tx, snapshot, project, parent string) (*snapshotStall, error) {
	var plan string
	if err := tx.QueryRow(`SELECT COALESCE((SELECT plan.id FROM backlog_plan_turns turn JOIN jobs plan ON plan.source_id=turn.source_id
		AND plan.kind='po_backlog_plan' AND plan.status='completed' WHERE turn.snapshot_id=? ORDER BY plan.rowid DESC LIMIT 1),'')`, snapshot).Scan(&plan); err != nil {
		return nil, err
	}
	// Never-started work: pending child jobs, saved ready issues not yet
	// admitted, and unsettled plan rows. Each keeps its saved admission.
	type waiting struct{ id, title, worker string }
	items, err := querySlice(tx, `SELECT 'job:'||j.id,c.title,j.agent_id FROM jobs j JOIN tasks c ON c.id=j.task_id
		JOIN po_work_items wi ON wi.child_task_id=j.task_id AND wi.parent_task_id=?
		WHERE j.status='pending' AND `+snapshotClaimFilter+`
		UNION ALL SELECT 'issue:'||i.issue_id,i.work_title,i.worker_id FROM backlog_snapshot_issues i
		WHERE i.snapshot_id=? AND i.disposition='ready' AND i.child_id IS NULL
		UNION ALL SELECT 'row:'||r.plan_job_id||':'||r.ordinal,r.item_key,'' FROM po_assignment_plan_rows r
		JOIN po_assignment_plans p ON p.job_id=r.plan_job_id WHERE p.parent_task_id=? AND `+unsettledProjectPlanRow+`
		ORDER BY 1`, func(rows *sql.Rows) (waiting, error) {
		var w waiting
		err := rows.Scan(&w.id, &w.title, &w.worker)
		return w, err
	}, parent, snapshot, parent)
	if err != nil {
		return nil, err
	}
	var uncertain int
	if err := tx.QueryRow(`SELECT count(*) FROM jobs j JOIN po_work_items wi ON wi.child_task_id=j.task_id AND wi.parent_task_id=?
		WHERE j.status='uncertain'`, parent).Scan(&uncertain); err != nil {
		return nil, err
	}
	stall := &snapshotStall{project: project, parent: parent}
	if len(items) == 0 {
		stall.exhausted = true
		stall.key = "backlog-stall:" + parent + ":" + plan + ":exhausted"
		reason := "no child job is pending or running and no saved backlog work remains to admit"
		if uncertain != 0 {
			reason += fmt.Sprintf("; %d child jobs have an uncertain outcome", uncertain)
		}
		stall.text = "Saved backlog work for a task stopped: " + reason + ". The task needs a decision; the service dispatched no further work."
		return stall, nil
	}
	fences := map[string]bool{}
	var parts, titles []string
	for _, w := range items {
		var fence string
		if err := tx.QueryRow(snapshotFenceSQL, w.worker, project).Scan(&fence); err != nil {
			return nil, err
		}
		for _, id := range strings.Split(fence, ",") {
			if id != "" {
				fences[id] = true
			}
		}
		parts = append(parts, w.id+"="+fence)
		if len(titles) < 5 {
			titles = append(titles, fmt.Sprintf("%q", truncateRunes(w.title, 80)))
		}
	}
	fenceIDs := make([]string, 0, len(fences))
	for id := range fences {
		fenceIDs = append(fenceIDs, id)
	}
	sort.Strings(fenceIDs)
	sum := sha256.Sum256([]byte(strings.Join(parts, ";")))
	stall.key = "backlog-fenced:" + parent + ":" + plan + ":" + hex.EncodeToString(sum[:8])
	held := "No uncertain job fences them; another claim condition (workspace, provider, project state or usage reserve) holds them."
	if len(fenceIDs) != 0 {
		held = "They are held by uncertain job " + strings.Join(fenceIDs, ", ") + " of the same worker or workspace lane."
	}
	stall.text = fmt.Sprintf("Saved backlog work for a task is waiting: %d never-started child items cannot start now (%s). %s "+
		"The project owner or Root must decide whether to transfer the work, wait for the fence to settle, or restaff. "+
		"The saved work stays admitted and starts automatically once it becomes eligible.", len(items), strings.Join(titles, ", "), held)
	if uncertain != 0 {
		stall.text += fmt.Sprintf(" %d child jobs have an uncertain outcome.", uncertain)
	}
	return stall, nil
}

func truncateRunes(text string, limit int) string {
	r := []rune(strings.TrimSpace(text))
	if len(r) <= limit {
		return string(r)
	}
	return string(r[:limit]) + "..."
}

// notify posts the stall once per key and reports whether this call posted
// it. A fenced stall is also made visible in the operator and Root room
// without changing the parent's status.
func (st *snapshotStall) notify(tx *sql.Tx) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM workflow_notices WHERE event_key=?)`, st.key).Scan(&exists); err != nil || exists {
		return false, err
	}
	if err := workflowNotice(tx, st.project, st.key, st.text); err != nil {
		return false, err
	}
	if st.exhausted {
		return true, nil
	}
	return true, operatorRootNotice(tx, st.project, st.parent, st.text)
}
