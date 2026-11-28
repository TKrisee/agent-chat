package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

var errMatchingOperatorWork = errors.New("matching tracked work exists")

// Ignore quoted blocks, fenced/inline code and quoted strings when deciding
// whether the current message contains any possible instruction at all.
func hasUnquotedOperatorText(text string) bool {
	fenced := false
	quote := rune(0)
	inline := false
	for _, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(trim, ">") {
			continue
		}
		var prev rune
		for _, r := range line {
			if r == '`' && quote == 0 {
				inline = !inline
				prev = r
				continue
			}
			if inline {
				prev = r
				continue
			}
			if quote != 0 {
				if r == quote {
					quote = 0
				}
				prev = r
				continue
			}
			switch r {
			case '"':
				quote = '"'
				prev = r
				continue
			case '“':
				quote = '”'
				prev = r
				continue
			case '\'':
				if prev == 0 || unicode.IsSpace(prev) || unicode.IsPunct(prev) {
					quote = '\''
					prev = r
					continue
				}
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return true
			}
			prev = r
		}
	}
	return false
}

// poIntakeSource verifies the current operator message and its actual routing,
// not quoted history or a model-authored assertion.
func poIntakeSource(tx *sql.Tx, a agent, project, source, kind string) (bool, error) {
	if a.Role != "po" || a.ID == "" || project == "" || a.Project != project || source == "" {
		return false, nil
	}
	var text string
	err := tx.QueryRow(`SELECT m.text FROM messages m JOIN projects p ON p.id=m.project_id JOIN agents owner ON owner.id=p.po_id AND owner.role='po' AND owner.project_id=p.id WHERE m.id=? AND m.project_id=? AND m.sender=? AND m.role='operator' AND m.task_id IS NULL AND p.po_id=? AND p.stopped=0 AND ((?='operator_message' AND m.recipient=? AND m.room_id=?) OR (?='project_message' AND m.recipient=? AND m.room_id=? AND (EXISTS(SELECT 1 FROM message_mentions x WHERE x.message_id=m.id AND x.agent_id=?) OR EXISTS(SELECT 1 FROM message_implicit_dispatch x WHERE x.message_id=m.id AND x.agent_id=?))))`, source, project, operator, a.ID, kind, a.ID, directRoom(operator, a.ID), kind, groupPrefix+project, groupPrefix+project, a.ID, a.ID).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return hasUnquotedOperatorText(text), nil
}
func (s *Service) proposeOperatorWork(tx *sql.Tx, a agent, j job, action runtimeapi.Action) error {
	if !j.Request.POIntake || j.Task != "" || action.Type != "propose_work" || (action.Project != "" && action.Project != j.Project) || strings.TrimSpace(action.Title) == "" || strings.TrimSpace(action.Body) == "" || len(action.Title) > 250 || len(action.Body) > 64*1024 || action.Recipient != "" || action.Task != "" || action.ReplyTo != "" || action.Provider != "" || action.Model != "" || action.Effort != "" || action.Category != "" || action.ModelReason != "" || len(action.DependsOn) != 0 {
		return fmt.Errorf("%w: invalid operator work proposal", errWorkflow)
	}
	ok, err := poIntakeSource(tx, a, j.Project, j.Source, j.Kind)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: operator work source unavailable", errWorkflow)
	}
	var n int
	if err = tx.QueryRow(`SELECT count(*) FROM po_operator_intakes WHERE source_id=?`, j.Source).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("%w: operator request already recorded", errWorkflow)
	}
	// Matching unfinished titles are reconciled by the PO, not duplicated.
	if err = tx.QueryRow(`SELECT count(*) FROM tasks t WHERE t.project_id=? AND lower(trim(t.title))=lower(trim(?)) AND (t.status!='completed' OR EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=t.id AND x.status IN ('pending','submitted','running','uncertain')) OR EXISTS(SELECT 1 FROM approvals x WHERE x.task_id=t.id AND x.status='pending') OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active'))`, j.Project, action.Title).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return errMatchingOperatorWork
	}
	task, assignment := newID(), newID()
	if _, err = tx.Exec(`INSERT INTO tasks VALUES(?,?,?,'assigned',?)`, task, j.Project, action.Title, a.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, task, j.Source); err != nil {
		return err
	}
	if err = addMessage(tx, assignment, "service", a.ID, "system", action.Body, j.Project, task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO po_operator_intakes(source_id,task_id,assignment_id,po_id,project_id) VALUES(?,?,?,?,?)`, j.Source, task, assignment, a.ID, j.Project); err != nil {
		return err
	}
	return s.enqueue(tx, a, j.Project, task, assignment, "assignment", "Plan the explicitly requested operator work using the pinned current operator message and its attachments. Preserve existing scope, stops, approvals, holds and uncertain effects; reconcile existing work before dispatch.")
}

func operatorAssignmentSource(tx *sql.Tx, task, project, po, jobID string) (string, bool, error) {
	var source string
	var n int
	err := tx.QueryRow(`SELECT count(*),COALESCE(min(m.id),'') FROM po_operator_intakes i JOIN jobs j ON j.source_id=i.assignment_id AND j.task_id=i.task_id AND j.project_id=i.project_id AND j.agent_id=i.po_id AND j.kind='assignment' JOIN messages m ON m.id=i.assignment_id AND m.sender='service' AND m.recipient=i.po_id AND m.role='system' AND m.task_id=i.task_id AND m.project_id=i.project_id JOIN messages origin ON origin.id=i.source_id AND origin.sender=? AND origin.role='operator' AND origin.project_id=i.project_id JOIN task_origins o ON o.task_id=i.task_id AND o.message_id=origin.id WHERE i.task_id=? AND i.project_id=? AND i.po_id=? AND (j.status='completed' OR j.id=?) AND COALESCE(j.diagnostic,'')='' AND length(trim(m.text))>0`, operator, task, project, po, jobID).Scan(&n, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if n == 0 {
		err = tx.QueryRow(`SELECT count(DISTINCT m.id),COALESCE(min(m.id),'') FROM po_operator_intakes i JOIN jobs j ON j.source_id=i.assignment_id AND j.task_id=i.task_id AND j.project_id=i.project_id AND j.agent_id=i.po_id AND j.kind='assignment' AND j.status='completed' JOIN messages m ON m.id=i.assignment_id AND m.sender='service' AND m.recipient=i.po_id AND m.role='system' AND m.task_id=i.task_id AND m.project_id=i.project_id JOIN messages origin ON origin.id=i.source_id AND origin.sender=? AND origin.role='operator' AND origin.project_id=i.project_id JOIN task_origins o ON o.task_id=i.task_id AND o.message_id=origin.id JOIN po_followups f ON f.assignment_id=m.id AND f.trigger_id=j.id JOIN po_assignment_corrections c ON c.source_id=f.source_id JOIN jobs correction ON correction.source_id=f.source_id AND correction.task_id=j.task_id AND correction.project_id=j.project_id AND correction.agent_id=j.agent_id AND correction.kind='po_followup' WHERE i.task_id=? AND i.project_id=? AND i.po_id=? AND (correction.id=? OR (correction.status='completed' AND COALESCE(correction.diagnostic,'')='') OR EXISTS(SELECT 1 FROM po_followups next JOIN jobs current ON current.source_id=next.source_id WHERE next.trigger_id=j.id AND next.assignment_id=m.id AND next.ordinal>f.ordinal AND (current.id=? OR (current.status='completed' AND COALESCE(current.diagnostic,'')='')) AND current.task_id=j.task_id AND current.project_id=j.project_id AND current.agent_id=j.agent_id AND current.kind='po_followup')) AND length(trim(m.text))>0`, operator, task, project, po, jobID, jobID).Scan(&n, &source)
		if err != nil {
			return "", false, err
		}
	}
	return source, n == 1, nil
}
