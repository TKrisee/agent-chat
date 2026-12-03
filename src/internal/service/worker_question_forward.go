package service

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const workerQuestionSchema = `
CREATE TABLE IF NOT EXISTS worker_question_forwards (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 source_message_id TEXT NOT NULL REFERENCES messages(id),
 origin_id TEXT NOT NULL REFERENCES messages(id),
 worker_id TEXT NOT NULL REFERENCES agents(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 recipient_id TEXT NOT NULL,
 UNIQUE(origin_id,recipient_id)
);
CREATE TABLE IF NOT EXISTS worker_question_answers (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 forward_id TEXT NOT NULL REFERENCES worker_question_forwards(message_id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 delivery_id TEXT UNIQUE REFERENCES messages(id),
 unavailable TEXT NOT NULL DEFAULT ''
);
`

func (s *Service) forwardWorkerQuestion(tx *sql.Tx, a agent, j job, action runtimeapi.Action) error {
	recipient := action.Recipient
	if recipient == "" {
		recipient = operator
	}
	if !runtimeapi.WorkerQuestionForwardAllowed(j.Request) || (recipient != operator && (recipient != root || a.Role != "po")) ||
		!reflect.DeepEqual(action, runtimeapi.Action{Type: action.Type, Project: action.Project, ReplyTo: action.ReplyTo, Recipient: action.Recipient, Body: action.Body}) {
		return fmt.Errorf("%w: invalid worker question forward", errWorkflow)
	}
	var input runtimeapi.Message
	for _, m := range j.Request.Context {
		if m.ID == action.ReplyTo {
			input = m
			break
		}
	}
	if input.ID == "" || input.ID != j.Source {
		return fmt.Errorf("%w: forward requires the exact source message of this turn", errWorkflow)
	}
	if a.ID == root {
		if bound, err := s.forwardProductQuestion(tx, j, action); bound || err != nil {
			return err
		}
	}
	var origin, worker, project string
	if a.Role == "po" {
		err := tx.QueryRow(`SELECT m.id,m.sender,m.project_id FROM messages m
			JOIN agents w ON w.id=m.sender AND w.role='worker' AND w.project_id=m.project_id
			JOIN projects p ON p.id=m.project_id AND p.po_id=m.recipient AND p.stopped=0
			WHERE m.id=? AND m.sender=? AND m.role='worker' AND m.recipient=? AND m.room_id=? AND m.text=?`,
			input.ID, input.Sender, a.ID, directRoom(input.Sender, a.ID), input.Text).Scan(&origin, &worker, &project)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: exact worker question unavailable", errWorkflow)
		}
		if err != nil {
			return err
		}
	} else {
		err := tx.QueryRow(`SELECT f.origin_id,f.worker_id,f.project_id FROM worker_question_forwards f
			JOIN messages m ON m.id=f.message_id AND m.recipient='root' AND m.role='po'
			JOIN projects p ON p.id=f.project_id AND p.po_id=m.sender AND p.stopped=0
			WHERE f.message_id=? AND f.source_message_id=f.origin_id AND f.recipient_id='root' AND m.sender=? AND m.room_id=? AND m.text=?`,
			input.ID, input.Sender, directRoom(input.Sender, root), input.Text).Scan(&origin, &worker, &project)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: exact PO forward unavailable", errWorkflow)
		}
		if err != nil {
			return err
		}
	}
	if project != action.Project || (j.Project != "" && j.Project != project) {
		return fmt.Errorf("%w: forward project changed", errWorkflow)
	}
	if err := requireCurrentRow(tx, "agent", worker); err != nil {
		return err
	}
	body := strings.TrimSpace(action.Body)
	if body == "" {
		body = input.Text
	}
	if strings.TrimSpace(body) == "" || len(body) > 8192 {
		return fmt.Errorf("%w: invalid forwarded question text", errWorkflow)
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM worker_question_forwards WHERE origin_id=? AND recipient_id=?)`, origin, recipient).Scan(&exists); err != nil || exists {
		return err
	}
	id := newID()
	if err := addMessage(tx, id, a.ID, recipient, a.Role, body, project, ""); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO worker_question_forwards VALUES(?,?,?,?,?,?)`, id, input.ID, origin, worker, project, recipient); err != nil {
		return err
	}
	if recipient == root {
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.enqueue(tx, manager, project, "", id, runtimeapi.RootWorkerQuestionKind, "Forward this exact question only.")
	}
	return nil
}

type workerQuestionRoute struct {
	origin, worker, project, po, answer string
	stopped                             bool
}

// resolvedWorkerQuestion verifies the explicit PO hop and, when present, the
// immediately preceding hop recorded by Root. Text never determines identity.
func resolvedWorkerQuestion(tx *sql.Tx, id, forward, recipient string) (workerQuestionRoute, error) {
	var r workerQuestionRoute
	err := tx.QueryRow(`
		SELECT question.id,question.sender,p.id,p.po_id,answer.text,p.stopped
		FROM worker_question_forwards final
		JOIN messages shown ON shown.id=final.message_id AND shown.recipient='operator'
		JOIN messages answer ON answer.id=? AND answer.sender='operator' AND answer.role='operator' AND answer.recipient=shown.sender AND answer.room_id=shown.room_id
		JOIN message_replies q ON q.message_id=answer.id AND q.parent_id=shown.id
		JOIN projects p ON p.id=final.project_id
		JOIN messages question ON question.id=final.origin_id AND question.sender=final.worker_id AND question.role='worker' AND question.project_id=p.id
		JOIN agents w ON w.id=question.sender AND w.role='worker' AND w.project_id=p.id
		WHERE final.message_id=? AND final.recipient_id='operator' AND shown.sender=?
		  AND question.recipient=p.po_id
		  AND (
		    (shown.role='po' AND shown.sender=p.po_id AND final.source_message_id=question.id)
		    OR
		    (shown.role='root' AND shown.sender='root' AND EXISTS(
		      SELECT 1 FROM worker_question_forwards hop
		      JOIN messages summary ON summary.id=hop.message_id AND summary.sender=p.po_id AND summary.role='po' AND summary.recipient='root'
		      WHERE hop.message_id=final.source_message_id AND hop.source_message_id=question.id
		        AND hop.origin_id=question.id AND hop.worker_id=w.id AND hop.project_id=p.id AND hop.recipient_id='root'
		    ))
		  )`, id, forward, recipient).Scan(&r.origin, &r.worker, &r.project, &r.po, &r.answer, &r.stopped)
	return r, err
}

func (s *Service) routeWorkerQuestionAnswer(tx *sql.Tx, id, parent, recipient string, attachments bool) (bool, bool, error) {
	var po, project string
	err := tx.QueryRow(`
		SELECT original.recipient,f.project_id FROM worker_question_forwards f
		JOIN messages m ON m.id=f.message_id AND m.sender=? AND m.recipient='operator'
		JOIN messages original ON original.id=f.origin_id
		WHERE f.message_id=? AND f.recipient_id='operator'`, recipient, parent).Scan(&po, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	route, err := resolvedWorkerQuestion(tx, id, parent, recipient)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, false, err
	}
	unavailable := ""
	switch {
	case attachments:
		unavailable = "attachments"
	case errors.Is(err, sql.ErrNoRows):
		unavailable = "route"
	case route.stopped:
		unavailable = "stopped"
	}
	if unavailable == "" {
		for _, agentID := range []string{route.po, route.worker} {
			if err := requireCurrentRow(tx, "agent", agentID); err != nil {
				if !errors.Is(err, errConflict) {
					return true, false, err
				}
				unavailable = "worker"
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO worker_question_answers(source_id,forward_id,po_id,unavailable) VALUES(?,?,?,?)`, id, parent, po, unavailable); err != nil {
		return true, false, err
	}
	if unavailable != "" {
		return true, false, nil
	}
	manager, err := getAgent(tx, route.po)
	if err != nil {
		return true, false, err
	}
	return true, true, s.enqueue(tx, manager, project, "", id, runtimeapi.POWorkerAnswerKind, "Relay the exact authenticated operator answer.")
}

func pinnedWorkerQuestionContext(tx *sql.Tx, req runtimeapi.Request, source string) ([]runtimeapi.Message, error) {
	query := `SELECT m.id,m.sender,m.role,m.text FROM worker_question_forwards f JOIN messages m ON m.id=f.message_id
		WHERE f.message_id=? AND f.project_id=? AND f.recipient_id='root' AND m.recipient='root' AND m.role='po'
		UNION SELECT m.id,m.sender,m.role,m.text FROM po_product_questions q JOIN messages m ON m.id=q.po_message_id
		WHERE q.po_message_id=? AND m.project_id=? AND m.recipient='root' AND m.role='po'`
	args := []any{source, req.ProjectID, source, req.ProjectID}
	want := 1
	if req.Kind != runtimeapi.RootWorkerQuestionKind {
		args = []any{source, req.ProjectID}
		query = `SELECT m.id,m.sender,m.role,m.text FROM worker_question_answers x
			JOIN worker_question_forwards f ON f.message_id=x.forward_id JOIN messages m ON m.id IN (f.origin_id,x.source_id)
			WHERE x.source_id=? AND f.project_id=? AND x.unavailable=''`
		if req.Kind == runtimeapi.POWorkerAnswerKind {
			query += ` AND x.po_id=?`
		} else {
			query += ` AND f.worker_id=? AND x.delivery_id IS NOT NULL`
		}
		query += ` ORDER BY m.seq`
		args = append(args, req.AgentID)
		want = 2
	}
	messages, err := querySlice(tx, query, func(r *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := r.Scan(&m.ID, &m.Sender, &m.Role, &m.Text)
		return m, err
	}, args...)
	if err != nil {
		return nil, err
	}
	if len(messages) != want {
		return nil, errConflict
	}
	return messages, nil
}

func (s *Service) relayWorkerQuestionAnswer(tx *sql.Tx, j job, action runtimeapi.Action) error {
	var forward, recipient, delivered string
	if err := tx.QueryRow(`SELECT x.forward_id,m.recipient,COALESCE(x.delivery_id,'')
		FROM worker_question_answers x JOIN messages m ON m.id=x.source_id
		WHERE x.source_id=? AND x.po_id=? AND x.unavailable=''`, j.Source, j.Agent).Scan(&forward, &recipient, &delivered); err != nil {
		return err
	}
	route, err := resolvedWorkerQuestion(tx, j.Source, forward, recipient)
	if err != nil {
		return err
	}
	if route.stopped || route.po != j.Agent || route.project != j.Project ||
		!reflect.DeepEqual(action, runtimeapi.Action{
			Type: runtimeapi.RelayWorkerAnswerAction, Project: route.project, ReplyTo: route.origin, Recipient: route.worker,
		}) {
		return fmt.Errorf("%w: exact worker answer relay required", errWorkflow)
	}
	for _, agentID := range []string{route.po, route.worker} {
		if err := requireCurrentRow(tx, "agent", agentID); err != nil {
			return err
		}
	}
	if delivered != "" {
		return nil
	}
	id := newID()
	if err := addMessage(tx, id, route.po, route.worker, "po", route.answer, route.project, ""); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, id, route.origin); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE worker_question_answers SET delivery_id=? WHERE source_id=?`, id, j.Source); err != nil {
		return err
	}
	worker, err := getAgent(tx, route.worker)
	if err != nil {
		return err
	}
	return s.enqueue(tx, worker, route.project, "", j.Source, runtimeapi.WorkerQuestionAnswerKind, "Respond directly to the operator about the exact question and answer.")
}

func (s *Service) applyWorkerQuestionConversation(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	context, err := pinnedWorkerQuestionContext(tx, j.Request, j.Source)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(context, j.Request.Context) || len(files) != 0 || len(result.Attachments) != 0 {
		return fmt.Errorf("%w: forwarded question conversation authority changed", errWorkflow)
	}
	switch j.Kind {
	case runtimeapi.RootWorkerQuestionKind:
		if j.Agent != root || len(result.Actions) != 1 || result.Actions[0].Type != runtimeapi.ForwardWorkerQuestionAction {
			return errWorkflow
		}
		a, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.forwardWorkerQuestion(tx, a, j, result.Actions[0])
	case runtimeapi.POWorkerAnswerKind:
		if len(result.Actions) != 1 || result.Actions[0].Type != runtimeapi.RelayWorkerAnswerAction {
			return errWorkflow
		}
		return s.relayWorkerQuestionAnswer(tx, j, result.Actions[0])
	default:
		if len(result.Actions) != 0 || strings.TrimSpace(result.Text) == "" {
			return errWorkflow
		}
		return addMessage(tx, newID(), j.Agent, operator, "worker", result.Text, j.Project, "")
	}
}
