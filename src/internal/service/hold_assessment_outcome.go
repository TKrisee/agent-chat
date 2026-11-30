package service

import "database/sql"

// registerHoldAssessmentOutcomes records only a completed, authenticated
// assessment of an active local hold. The existing parent outcome dispatcher
// decides when the parent may consume it; this never resolves the hold.
func (s *Service) registerHoldAssessmentOutcomes(tx *sql.Tx, project string) error {
	_, err := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id)
	 SELECT j.id,w.parent_task_id,h.task_id
	 FROM local_hold_investigations i
	 JOIN task_holds h ON h.job_id=i.hold_job_id AND h.status='active'
	 JOIN task_local_holds l ON l.job_id=h.job_id
	 JOIN task_local_supervisions sup ON sup.source_id=i.supervisor_source_id AND sup.hold_job_id=h.job_id
	 JOIN jobs j ON j.source_id=i.source_id AND j.kind='po_hold_investigation' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND j.task_id=h.task_id AND j.project_id=h.project_id AND j.agent_id=h.po_id
	 JOIN messages assessment ON assessment.id=i.assessment_id AND assessment.sender=h.po_id AND assessment.recipient=h.po_id AND assessment.role='po' AND assessment.task_id=h.task_id AND assessment.project_id=h.project_id AND length(trim(assessment.text))>0
	 JOIN tasks child ON child.id=h.task_id AND child.status='blocked' AND child.owner_id=h.po_id AND child.project_id=h.project_id
	 JOIN po_work_items w ON w.child_task_id=child.id
	 JOIN tasks parent ON parent.id=w.parent_task_id AND parent.project_id=h.project_id AND parent.owner_id=h.po_id AND parent.status='assigned'
	 JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0
	 JOIN agents a ON a.id=h.po_id AND a.project_id=h.project_id AND a.role='po'
	 WHERE (?='' OR h.project_id=?) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (parent.id,child.id)) OR (r.kind='agent' AND r.id=h.po_id))
	 ON CONFLICT(job_id) DO NOTHING`, project, project)
	return err
}
