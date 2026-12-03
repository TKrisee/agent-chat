package service

import (
	"database/sql"
	"errors"
	"strings"
)

// Older assessments persisted the claim-time offer in the standard request
// instructions. Import only the canonical service-rendered offer on the exact
// original source, retaining all original records and result bytes.
func adoptLegacyBacklogTransferTurn(tx *sql.Tx, snapshot, source string) error {
	var legacySnapshot, legacySource, trigger string
	err := tx.QueryRow(`SELECT a.snapshot_id,a.source_id,a.failed_job_id
		FROM backlog_transfer_assessments a
		JOIN backlog_snapshots b ON b.id=a.snapshot_id
		JOIN po_followups f ON f.source_id=a.source_id AND f.trigger_id=a.failed_job_id AND f.assignment_id=b.assignment_id
			AND f.ordinal=2 AND f.phase='assigned' AND f.note_id IS NULL AND f.review_id IS NULL
		JOIN messages m ON m.id=f.source_id AND m.sender='service' AND m.role='system' AND m.recipient=b.po_id
			AND m.project_id=b.project_id AND m.task_id=b.parent_id
		JOIN jobs j ON j.source_id=f.source_id AND j.agent_id=b.po_id AND j.project_id=b.project_id AND j.task_id=b.parent_id
			AND j.kind='po_followup'
		WHERE (a.snapshot_id=? OR a.source_id=?) AND NOT EXISTS(SELECT 1 FROM backlog_transfer_turns turn WHERE turn.source_id=a.source_id)`,
		snapshot, source).Scan(&legacySnapshot, &legacySource, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO backlog_transfer_turns(source_id,snapshot_id,trigger_id) VALUES(?,?,?)`, legacySource, legacySnapshot, trigger); err != nil {
		return err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs j WHERE j.source_id=?`, legacySource))
	if err != nil {
		return err
	}
	var attempted bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_attempt_timing WHERE job_id=?)`, raw.ID).Scan(&attempted); err != nil || !attempted {
		return err
	}
	if err := raw.decodeRequest(); err != nil {
		return err
	}
	if raw.Request.AgentID != raw.Agent || raw.Request.ProjectID != raw.Project || raw.Request.TaskID != raw.Task || raw.Request.Kind != raw.Kind {
		return nil
	}
	children, workers := legacyBacklogTransferOffer(raw.Request.Instructions)
	for _, child := range children {
		for _, worker := range workers {
			if _, err := tx.Exec(`INSERT INTO backlog_transfer_offered_pairs(snapshot_id,child_job_id,destination_id,source_id)
				SELECT i.snapshot_id,j.id,a.id,?
				FROM backlog_snapshot_issues i
				JOIN jobs j ON j.task_id=i.child_id AND j.agent_id=i.worker_id AND j.project_id=?
				JOIN agents a ON a.id=? AND a.project_id=j.project_id AND a.role='worker' AND a.id<>j.agent_id
				WHERE i.snapshot_id=? AND i.child_id=? AND j.id=? AND i.issue_id=?
				ON CONFLICT(snapshot_id,child_job_id,destination_id) DO NOTHING`,
				legacySource, raw.Project, worker, legacySnapshot, child.task, child.job, child.issue); err != nil {
				return err
			}
		}
	}
	return nil
}

type legacyTransferChild struct {
	issue, task, job string
}

func legacyBacklogTransferOffer(instructions string) ([]legacyTransferChild, []string) {
	const childHeader = "\nExisting snapshot work eligible for transfer before its first start:\n"
	const workerHeader = "\nEligible transfer destinations:\n"
	_, offer, found := strings.Cut(instructions, childHeader)
	if !found {
		return nil, nil
	}
	childLines, offer, found := strings.Cut(offer, workerHeader)
	if !found {
		return nil, nil
	}
	workerLines, _, found := strings.Cut(offer, "\nWhen the instructions for this turn allow it, use transfer_snapshot_work with project ")
	if !found {
		return nil, nil
	}
	var children []legacyTransferChild
	for _, line := range strings.Split(childLines, "\n") {
		issue, child, ok := strings.Cut(strings.TrimPrefix(line, "- "), ": child ")
		task, child, named := strings.Cut(child, ", current owner ")
		_, job, queued := strings.Cut(child, "), queued job ")
		job, _, _ = strings.Cut(job, "; original brief (quoted context): ")
		if !strings.HasPrefix(line, "- ") || !ok || !named || !queued || !clientID.MatchString(task) || !clientID.MatchString(job) {
			return nil, nil
		}
		children = append(children, legacyTransferChild{issue: issue, task: task, job: job})
	}
	var workers []string
	for _, line := range strings.Split(workerLines, "\n") {
		suffix := strings.LastIndex(line, " (")
		if !strings.HasPrefix(line, "- ") || suffix < 0 || !strings.HasSuffix(line, ")") {
			return nil, nil
		}
		id := line[suffix+2 : len(line)-1]
		if !clientID.MatchString(id) {
			return nil, nil
		}
		workers = append(workers, id)
	}
	return children, workers
}
