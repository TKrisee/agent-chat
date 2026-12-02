package service

import (
	"database/sql"
	"errors"
	"strings"
)

const rejectedBacklogFollowup = "invalid runtime result: follow-up assignment unavailable"
const legacyUncertainWorkerPlanningPrefix = "worker "
const legacyUncertainWorkerPlanningSuffix = " has an uncertain work outcome; choose another eligible worker for independent work and do not replay or replace the uncertain work"
const backlogChildNeverLaunched = "Backlog plan authority changed before launch; no action was taken."

// Recover a proved legacy bookkeeping block on an already accepted snapshot.
// The second branch recognizes the original recovery assessment hitting the
// worker fence at its last allotted turn. It never removes that fence.
func (s *Service) recoverBacklogFollowup(tx *sql.Tx, snapshot string) error {
	var project, parent, failed, failedSource, po, trigger, assignment, diagnostic string
	err := tx.QueryRow(`SELECT b.project_id,b.parent_id,j.id,j.source_id,b.po_id,trigger.id,b.assignment_id,j.diagnostic FROM backlog_snapshots b
		JOIN authorized_root_backlog_intakes intake ON intake.origin_id=b.grant_origin AND intake.project_id=b.project_id AND intake.po_id=b.po_id
		JOIN root_backlog_grants g ON g.origin_id=intake.origin_id AND g.goal_revision=b.goal_revision
		JOIN projects p ON p.id=b.project_id AND p.po_id=b.po_id AND p.stopped=0
		JOIN tasks t ON t.id=b.parent_id AND t.project_id=p.id AND t.owner_id=p.po_id AND t.status='blocked'
		JOIN jobs j ON j.task_id=t.id AND j.project_id=p.id AND j.agent_id=p.po_id AND j.kind='po_followup'
		  AND j.status='completed' AND j.result IS NOT NULL
		JOIN job_attempt_timing attempt ON attempt.job_id=j.id AND attempt.ordinal=(SELECT max(x.ordinal) FROM job_attempt_timing x WHERE x.job_id=j.id)
		  AND attempt.invoked_at IS NOT NULL AND attempt.returned_at>=attempt.invoked_at
		  AND attempt.settled_at>=attempt.returned_at AND attempt.outcome='completed'
		JOIN po_followups f ON f.source_id=j.source_id AND f.assignment_id=b.assignment_id AND f.phase='assigned'
		  AND f.note_id IS NULL AND f.review_id IS NULL
		JOIN jobs trigger ON trigger.id=f.trigger_id AND trigger.kind='po_backlog_plan'
		  AND trigger.project_id=p.id AND trigger.agent_id=p.po_id AND trigger.status='completed' AND trigger.result IS NOT NULL AND COALESCE(trigger.diagnostic,'')=''
		JOIN backlog_plan_turns turn ON turn.source_id=trigger.source_id AND turn.snapshot_id=b.id
		JOIN workflow_notices blocked ON blocked.event_key='blocked:'||j.id AND blocked.project_id=p.id
		WHERE b.id=? AND b.status='planning'
		AND ((j.diagnostic=? AND EXISTS(SELECT 1 FROM po_parent_outcome_events e JOIN backlog_snapshot_issues i ON i.snapshot_id=b.id AND i.child_id=e.child_task_id
			JOIN jobs receipt ON receipt.id=e.job_id AND receipt.task_id=i.child_id AND receipt.agent_id=b.po_id AND receipt.project_id=b.project_id
			WHERE e.parent_task_id=b.parent_id AND e.delivered_source_id=j.source_id AND receipt.kind IN ('review','po_followup') AND receipt.status='completed' AND receipt.result IS NOT NULL AND COALESCE(receipt.diagnostic,'')=''))
		OR (f.ordinal=2 AND EXISTS(SELECT 1 FROM backlog_followup_recovery_assessments assessment
			JOIN backlog_followup_recoveries prior ON prior.failed_job_id=assessment.failed_job_id AND prior.snapshot_id=b.id
			WHERE assessment.source_id=j.source_id)
			AND EXISTS(SELECT 1 FROM jobs uncertain JOIN agents worker ON worker.id=uncertain.agent_id AND worker.role='worker'
			  AND worker.project_id=b.project_id JOIN job_timing settled ON settled.job_id=uncertain.id
			  WHERE uncertain.kind='work' AND uncertain.status='uncertain' AND uncertain.project_id=b.project_id
			  AND settled.settled_at<=attempt.returned_at AND j.diagnostic=?||worker.id||?)))
		AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.disposition='')
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>j.id
			AND (other.rowid>j.rowid OR other.status IN ('pending','submitted','running','uncertain')))
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
			OR (r.kind='agent' AND r.id=p.po_id) OR (r.kind='job' AND r.id IN (j.id,trigger.id)))
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM project_goals goal WHERE goal.project_id=p.id AND goal.status<>'active')
		AND NOT EXISTS(SELECT 1 FROM project_goal_revisions revision WHERE revision.project_id=p.id AND revision.revision<>b.goal_revision)
		AND NOT EXISTS(SELECT 1 FROM backlog_followup_recoveries recovery WHERE recovery.failed_job_id=j.id)`,
		snapshot, rejectedBacklogFollowup, legacyUncertainWorkerPlanningPrefix, legacyUncertainWorkerPlanningSuffix).Scan(&project, &parent, &failed, &failedSource, &po, &trigger, &assignment, &diagnostic)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO backlog_followup_recoveries(failed_job_id,snapshot_id) VALUES(?,?)`, failed, snapshot); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=? AND status='blocked'`, parent); err != nil {
		return err
	}
	if err := rearmUnlaunchedBacklogChildren(tx, snapshot, failed); err != nil {
		return err
	}
	if diagnostic == rejectedBacklogFollowup {
		if err := s.enqueueBacklogRecoveryAssessment(tx, snapshot, project, parent, po, trigger, assignment, failed, failedSource); err != nil {
			return err
		}
	} else if err := recordBacklogTransferAssessmentAnchor(tx, snapshot, failed); err != nil {
		return err
	}
	return workflowNotice(tx, project, "backlog-followup-recovered:"+failed,
		"The saved backlog plan can admit its remaining eligible work. The failed follow-up actions were not replayed, and accepted results are retained.")
}

// Keep the original outcome delivery and create one independent decision with the
// existing assignment and current, accepted evidence. Never pass the failed output.
func (s *Service) enqueueBacklogRecoveryAssessment(tx *sql.Tx, snapshot, project, parent, po, trigger, assignment, failed, failedSource string) error {
	var occupied bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_followups WHERE trigger_id=? AND phase='assigned' AND ordinal=2)`, trigger).Scan(&occupied); err != nil || occupied {
		return err
	}
	type acceptedEvidence struct {
		job, description string
		previous         bool
	}
	evidence, err := querySlice(tx, `SELECT event.job_id, COALESCE(event.delivered_source_id=?,0), i.issue_id,report.id,substr(report.text,1,1000)
		FROM po_parent_outcome_events event
		JOIN backlog_snapshot_issues i ON i.snapshot_id=? AND i.child_id=event.child_task_id
		JOIN tasks child ON child.id=i.child_id AND child.status='completed' AND child.owner_id=?
		JOIN accepted_task_reports a ON a.task_id=child.id AND a.job_id=event.job_id
		JOIN jobs review ON review.id=a.job_id AND review.task_id=child.id AND review.project_id=? AND review.agent_id=child.owner_id
		  AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
		JOIN messages report ON report.id=a.message_id AND report.task_id=child.id AND report.project_id=review.project_id
		  AND report.sender=child.owner_id AND report.recipient=child.owner_id AND report.role='po' AND report.room_id=?
		WHERE event.parent_task_id=? AND (event.delivered_source_id=? OR event.delivered_source_id IS NULL)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=child.id) OR (r.kind='job' AND r.id=review.id))
		ORDER BY event.delivered_source_id IS NULL,i.ordinal LIMIT 8`, func(rows *sql.Rows) (acceptedEvidence, error) {
		var entry acceptedEvidence
		var issue, report, summary string
		err := rows.Scan(&entry.job, &entry.previous, &issue, &report, &summary)
		entry.description = issue + " (accepted report " + report + "): " + summary
		return entry, err
	}, failedSource, snapshot, po, project, directRoom(po, po), parent, failedSource)
	if err != nil || len(evidence) == 0 || !evidence[0].previous {
		return err
	}
	a, err := getAgent(tx, po)
	if err != nil {
		return err
	}
	source := newID()
	var summaries []string
	for _, entry := range evidence {
		summaries = append(summaries, entry.description)
	}
	const instructions = "Make a fresh planning decision under the existing assignment using the accepted reports identified in this service message and their pinned evidence. Address any remaining qualifications within the existing scope. Keep accepted work and existing assignments intact. Delegate any necessary new deliverables only through ordinary worker assignments. Use current prerequisites and leave blocked work pending. Do not replay a failed proposal."
	if err := addMessage(tx, source, "service", po, "system", instructions+"\n\nAccepted reports for this planning decision:\n"+strings.Join(summaries, "\n"), project, parent); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,2,'assigned',?)`, source, trigger, assignment); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO backlog_followup_recovery_assessments(failed_job_id,source_id) VALUES(?,?)`, failed, source); err != nil {
		return err
	}
	if err := s.enqueue(tx, a, project, parent, source, "po_followup", instructions); err != nil {
		return err
	}
	for _, entry := range evidence {
		if !entry.previous {
			if _, err := tx.Exec(`UPDATE po_parent_outcome_events SET delivered_source_id=? WHERE job_id=? AND delivered_source_id IS NULL`, source, entry.job); err != nil {
				return err
			}
		}
	}
	return nil
}

func rearmUnlaunchedBacklogChildren(tx *sql.Tx, snapshot, failed string) error {
	type child struct {
		job, task string
		settled   int64
	}
	children, err := querySlice(tx, `SELECT j.id,t.id,timing.settled_at
		FROM backlog_snapshot_issues i
		JOIN tasks t ON t.id=i.child_id AND t.status='blocked' AND t.owner_id=i.worker_id
		JOIN jobs j ON j.task_id=t.id AND j.project_id=t.project_id AND j.agent_id=i.worker_id AND j.kind='work'
		  AND j.status='completed' AND j.diagnostic=? AND j.result IS NULL
		JOIN job_timing timing ON timing.job_id=j.id
		WHERE i.snapshot_id=? AND i.disposition='ready' AND timing.settled_at >=
			(SELECT f.settled_at FROM job_timing f WHERE f.job_id=?)
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id)
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.task_id=t.id AND other.id<>j.id)
		AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
		AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=t.id AND a.status='pending')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id)
			OR (r.kind='agent' AND r.id=j.agent_id) OR (r.kind='job' AND r.id=j.id))
		AND NOT EXISTS(SELECT 1 FROM backlog_no_launch_rearms old WHERE old.job_id=j.id)`, func(rows *sql.Rows) (child, error) {
		var c child
		err := rows.Scan(&c.job, &c.task, &c.settled)
		return c, err
	}, backlogChildNeverLaunched, snapshot, failed)
	if err != nil {
		return err
	}
	for _, c := range children {
		if _, err := tx.Exec(`INSERT INTO backlog_no_launch_rearms(job_id,failed_job_id,diagnostic,settled_at) VALUES(?,?,?,?)`,
			c.job, failed, backlogChildNeverLaunched, c.settled); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET status='queued' WHERE id=?`, c.task); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET status='pending',diagnostic=NULL,next_at=? WHERE id=?`, now(), c.job); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE job_timing SET settled_at=NULL WHERE job_id=?`, c.job); err != nil {
			return err
		}
	}
	return nil
}
