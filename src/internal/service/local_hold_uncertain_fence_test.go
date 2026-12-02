package service

import "database/sql"

// A service-owned answer plus a durable binding lets the product identify the
// interrupted job as read-only even when no assessment result was ever saved.
func seedUncertainInformationalAssessment(tx *sql.Tx, hold string) error {
	var project, task, po string
	if err := tx.QueryRow(`SELECT project_id,task_id,po_id FROM task_holds WHERE job_id=?`, hold).Scan(&project, &task, &po); err != nil {
		return err
	}
	progress, approval, answer, id := newID(), newID(), newID(), newID()
	if err := addMessage(tx, progress, po, root, "po", "Earlier progress on the held task.", project, task); err != nil {
		return err
	}
	if err := addMessage(tx, answer, "service", po, "system", "Earlier informational operator answer.", project, task); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO po_progress_notes VALUES(?); INSERT INTO po_explicit_progress VALUES(?);
		INSERT INTO approvals VALUES(?,?,?,'root','Earlier question','Informational only.','approved');
		INSERT INTO local_hold_operator_approvals VALUES(?,?,?);
		INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
		VALUES(?,?,?,?,?,'po_hold_answer_assessment','uncertain',X'7B7D',0);
		INSERT INTO local_hold_answer_assessments(approval_id,answer_id,job_id) VALUES(?,?,?)`,
		progress, progress, approval, project, task, approval, hold, progress, id, po, project, task, answer, approval, answer, id)
	return err
}
