package service

import (
	"database/sql"
	"errors"
)

// technicalHoldReviewCurrent checks the exact new opt-in hold and its current
// direct assignment. It never treats an older unclassified hold as eligible.
func (s *Service) technicalHoldReviewCurrent(tx *sql.Tx, source, task, project, po, exclude string) (bool, error) {
	var hold string
	err := tx.QueryRow(`SELECT h.job_id FROM po_technical_hold_reviews x
		JOIN po_technical_holds th ON th.job_id=x.hold_job_id JOIN task_holds h ON h.job_id=th.job_id
		JOIN tasks t ON t.id=h.task_id AND t.project_id=h.project_id AND t.owner_id=h.po_id AND t.status='blocked'
		JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
		JOIN agents a ON a.id=h.po_id AND a.project_id=p.id AND a.role='po'
		JOIN direct_root_assignments d ON d.task_id=t.id AND d.project_id=p.id AND d.po_id=a.id AND d.assignment_id=h.assignment_id
		JOIN task_origins o ON o.task_id=t.id AND o.message_id=d.origin_id
		JOIN messages evidence ON evidence.id=x.evidence_id AND evidence.project_id=p.id AND evidence.sender=a.id AND evidence.role='po'
		WHERE x.source_id=? AND h.task_id=? AND h.project_id=? AND h.po_id=? AND h.status='active'
		AND (EXISTS(SELECT 1 FROM task_local_supervisions sup JOIN accepted_task_reports r ON r.task_id=sup.recovery_task_id AND r.message_id=evidence.id JOIN jobs completed ON completed.id=r.job_id AND completed.project_id=p.id AND completed.agent_id=a.id AND completed.status='completed' AND COALESCE(completed.diagnostic,'')='' JOIN tasks recovery ON recovery.id=sup.recovery_task_id AND recovery.project_id=p.id AND recovery.owner_id=a.id AND recovery.status='completed' WHERE sup.hold_job_id=h.job_id AND evidence.task_id=recovery.id AND evidence.recipient='root')
		 OR EXISTS(SELECT 1 FROM local_hold_investigations i JOIN jobs assessment ON assessment.source_id=i.source_id AND assessment.kind='po_hold_investigation' AND assessment.task_id=t.id AND assessment.project_id=p.id AND assessment.agent_id=a.id AND assessment.status='completed' AND COALESCE(assessment.diagnostic,'')='' WHERE i.hold_job_id=h.job_id AND i.assessment_id=evidence.id AND evidence.task_id=t.id AND evidence.recipient=a.id))
		AND COALESCE((SELECT status FROM project_goals WHERE project_id=p.id),'')=d.goal_status
		AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=p.id),'')=d.goal_revision
		AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id IN (h.job_id,d.root_job_id)))
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.agent_id=a.id AND other.status='uncertain' AND NOT `+localHoldReadOnlyJob+`)`, source, task, project, po).Scan(&hold)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	h, ok, err := s.activeTaskHold(tx, task)
	if err != nil || !ok || h.job != hold {
		return false, err
	}
	allowed, err := s.holdCanResolveExcluding(tx, h, exclude, false)
	if err != nil || !allowed {
		return false, err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, hold))
	if err != nil {
		return false, err
	}
	if err = raw.decodeRequest(); err != nil {
		return false, err
	}
	owner, err := getAgent(tx, po)
	if err != nil {
		return false, err
	}
	private, err := poHasPrivateOperatorInput(tx, raw.job, owner)
	return !private, err
}

// scheduleTechnicalHoldReviews consumes only an app-linked accepted report or
// a completed private assessment, once per explicitly classified hold.
func (s *Service) scheduleTechnicalHoldReviews(tx *sql.Tx, project string) error {
	type candidate struct{ hold, task, project, po, evidence string }
	rows, err := querySlice(tx, `SELECT h.job_id,h.task_id,h.project_id,h.po_id,m.id FROM po_technical_holds th
		JOIN task_holds h ON h.job_id=th.job_id AND h.status='active'
		JOIN messages m ON m.id=(SELECT evidence.id FROM messages evidence WHERE evidence.id IN (
		 SELECT r.message_id FROM task_local_supervisions sup JOIN accepted_task_reports r ON r.task_id=sup.recovery_task_id
		 JOIN jobs completed ON completed.id=r.job_id AND completed.task_id=sup.recovery_task_id AND completed.project_id=h.project_id AND completed.agent_id=h.po_id AND completed.status='completed' AND COALESCE(completed.diagnostic,'')=''
		 JOIN tasks recovery ON recovery.id=sup.recovery_task_id AND recovery.project_id=h.project_id AND recovery.owner_id=h.po_id AND recovery.status='completed'
		 WHERE sup.hold_job_id=h.job_id
		 UNION SELECT i.assessment_id FROM local_hold_investigations i JOIN jobs assessment ON assessment.source_id=i.source_id AND assessment.kind='po_hold_investigation' AND assessment.task_id=h.task_id AND assessment.project_id=h.project_id AND assessment.agent_id=h.po_id AND assessment.status='completed' AND COALESCE(assessment.diagnostic,'')='' WHERE i.hold_job_id=h.job_id AND i.assessment_id IS NOT NULL
		) AND evidence.project_id=h.project_id AND evidence.sender=h.po_id AND evidence.role='po' ORDER BY evidence.seq LIMIT 1)
		WHERE (?='' OR h.project_id=?) AND NOT EXISTS(SELECT 1 FROM po_technical_hold_reviews x WHERE x.hold_job_id=h.job_id) ORDER BY h.rowid`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.hold, &c.task, &c.project, &c.po, &c.evidence)
		return c, err
	}, project, project)
	if err != nil {
		return err
	}
	for _, c := range rows {
		if _, err = tx.Exec(`SAVEPOINT technical_hold_candidate`); err != nil {
			return err
		}
		source := newID()
		if err = addMessage(tx, source, "service", c.po, "system", "New evidence is available for your explicitly classified technical hold. Assess only this held task and the pinned evidence.", c.project, c.task); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO po_technical_hold_reviews(hold_job_id,source_id,evidence_id) VALUES(?,?,?)`, c.hold, source, c.evidence); err != nil {
			return err
		}
		current, e := s.technicalHoldReviewCurrent(tx, source, c.task, c.project, c.po, "")
		if e != nil {
			return e
		}
		if !current {
			if _, err = tx.Exec(`ROLLBACK TO technical_hold_candidate`); err != nil {
				return err
			}
			if _, err = tx.Exec(`RELEASE technical_hold_candidate`); err != nil {
				return err
			}
			continue
		}
		owner, e := getAgent(tx, c.po)
		if e != nil {
			return e
		}
		if e = s.enqueue(tx, owner, c.project, c.task, source, "po_hold_investigation", "Review the exact new evidence. If the technical blocker is actually resolved within the original authority, return resolve_hold for this exact task; otherwise return a factual text assessment and keep the hold. Do not repeat effects or bypass any stop, approval or uncertainty."); e != nil {
			return e
		}
		if _, err = tx.Exec(`RELEASE technical_hold_candidate`); err != nil {
			return err
		}
	}
	return nil
}
