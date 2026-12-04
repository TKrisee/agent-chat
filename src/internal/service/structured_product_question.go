package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

var choiceOptionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$`)

func validateProductChoice(choice *runtimeapi.ProductChoice) error {
	if choice == nil || len(choice.Options) < 2 || len(choice.Options) > 12 || len(choice.SelectedIDs) != 0 ||
		choice.MinSelections < 1 || choice.MinSelections > choice.MaxSelections || choice.MaxSelections > len(choice.Options) ||
		(choice.Mode != "single" && choice.Mode != "multiple") ||
		(choice.Mode == "single" && (choice.MinSelections != 1 || choice.MaxSelections != 1)) ||
		(choice.Mode == "multiple" && choice.MaxSelections < 2) {
		return workItemPlanning("a product choice requires 2–12 options and valid single or multiple selection limits")
	}
	ids, labels := map[string]bool{}, map[string]bool{}
	for _, option := range choice.Options {
		label := strings.TrimSpace(option.Label)
		folded := strings.ToLower(label)
		if !choiceOptionID.MatchString(option.ID) || ids[option.ID] || label == "" || label != option.Label ||
			len(label) > 240 || !utf8.ValidString(label) || strings.ContainsAny(label, "\r\n\x00") || labels[folded] {
			return workItemPlanning("choice options require distinct stable IDs and distinct readable labels")
		}
		ids[option.ID], labels[folded] = true, true
	}
	return nil
}

func persistProductChoice(tx *sql.Tx, origin, visible string, choice *runtimeapi.ProductChoice) error {
	if choice == nil {
		return nil
	}
	if err := validateProductChoice(choice); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO product_choice_cards(origin_id,message_id,mode,minimum,maximum) VALUES(?,?,?,?,?)",
		origin, nullIfEmpty(visible), choice.Mode, choice.MinSelections, choice.MaxSelections); err != nil {
		return err
	}
	for i, option := range choice.Options {
		if _, err := tx.Exec("INSERT INTO product_choice_options(origin_id,id,ordinal,label) VALUES(?,?,?,?)", origin, option.ID, i, option.Label); err != nil {
			return err
		}
	}
	return nil
}

func readProductChoice(tx *sql.Tx, message string) (origin, answer, note string, choice *runtimeapi.ProductChoice, err error) {
	var v runtimeapi.ProductChoice
	err = tx.QueryRow("SELECT origin_id,COALESCE(answer_id,''),note,mode,minimum,maximum FROM product_choice_cards WHERE message_id=?", message).
		Scan(&origin, &answer, &note, &v.Mode, &v.MinSelections, &v.MaxSelections)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", nil, nil
	}
	if err != nil {
		return
	}
	type row struct {
		option   runtimeapi.ProductChoiceOption
		selected bool
	}
	options, err := querySlice(tx, `SELECT o.id,o.label,EXISTS(SELECT 1 FROM product_choice_selections s WHERE s.origin_id=o.origin_id AND s.option_id=o.id)
	FROM product_choice_options o WHERE o.origin_id=? ORDER BY ordinal`, func(r *sql.Rows) (row, error) {
		var v row
		err := r.Scan(&v.option.ID, &v.option.Label, &v.selected)
		return v, err
	}, origin)
	if err != nil {
		return "", "", "", nil, err
	}
	for _, option := range options {
		v.Options = append(v.Options, option.option)
		if option.selected {
			v.SelectedIDs = append(v.SelectedIDs, option.option.ID)
		}
	}
	return origin, answer, note, &v, nil
}

type openProductQuestion struct {
	RoomID            string                    `json:"room_id"`
	Attachments       []AttachmentRef           `json:"attachments,omitempty"`
	MessageID         string                    `json:"message_id"`
	Project           string                    `json:"project_id"`
	Task              string                    `json:"task_id"`
	Sender            string                    `json:"sender"`
	Title             string                    `json:"title"`
	Body              string                    `json:"body"`
	Choice            *runtimeapi.ProductChoice `json:"choice,omitempty"`
	Answerable        *bool                     `json:"answerable,omitempty"`
	UnavailableReason string                    `json:"unavailable_reason,omitempty"`
	reportID          string
	acceptedFeedback  string
	projectReady      bool
}

func (s *Service) listProductQuestions(w http.ResponseWriter, r *http.Request) {
	tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		httpFailure(w, err)
		return
	}
	defer tx.Rollback()
	questions, err := querySlice(tx, `SELECT shown.id,shown.room_id,COALESCE(shown.project_id,''),COALESCE(shown.task_id,''),original.sender,original.text,shown.text,COALESCE(q.report_id,''),
	shown.project_id IS NULL OR EXISTS(SELECT 1 FROM projects p WHERE p.id=shown.project_id AND p.stopped=0),COALESCE(feedback.report_id,'')
	FROM messages shown
	LEFT JOIN po_product_questions q ON q.root_message_id=shown.id
	LEFT JOIN product_choice_cards choice ON choice.message_id=shown.id
	LEFT JOIN accepted_report_feedback feedback ON feedback.question_id=shown.id
	JOIN messages original ON original.id=COALESCE(q.po_message_id,choice.origin_id)
	WHERE shown.sender='root' AND shown.recipient='operator' AND shown.role='root' AND shown.room_id='dm:operator:root'
	AND (q.po_message_id IS NOT NULL AND q.answer_id IS NULL OR q.po_message_id IS NULL AND choice.answer_id IS NULL)
 AND NOT EXISTS(SELECT 1 FROM product_question_external_resolutions r WHERE r.question_id=q.po_message_id)
	ORDER BY shown.seq DESC`, func(rows *sql.Rows) (openProductQuestion, error) {
		var v openProductQuestion
		var original, visible string
		err := rows.Scan(&v.MessageID, &v.RoomID, &v.Project, &v.Task, &v.Sender, &original, &visible, &v.reportID, &v.projectReady, &v.acceptedFeedback)
		v.Title, _, _ = strings.Cut(original, "\n\n")
		if v.Sender != root && !strings.HasPrefix(visible, v.Title+"\n\n") {
			v.Title, v.Body = "Project decision", visible
		} else {
			v.Body = strings.TrimPrefix(visible, v.Title+"\n\n")
		}
		return v, err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	visible := make([]openProductQuestion, 0, len(questions))
	for _, question := range questions {
		reason := ""
		if !question.projectReady {
			reason = "This project is stopped."
		}
		if question.reportID != "" {
			// The accepted report UUID is unique; this probes only the pinned
			// receipt, review, assignment, and their current task/worker rows.
			rows, err := querySlice(tx, "SELECT "+productAnswerUnavailableReason+productReceiptProvenance+" AND a.message_id=?",
				func(row *sql.Rows) (string, error) {
					var reason string
					err := row.Scan(&reason)
					return reason, err
				}, question.Task, question.Project, question.Sender, question.reportID)
			if err != nil {
				httpFailure(w, err)
				return
			}
			if len(rows) != 1 {
				continue
			}
			reason = rows[0]
		}
		if reason == "" && question.acceptedFeedback != "" {
			_, err := readAcceptedFeedbackReport(tx, question.Project, question.Sender, question.acceptedFeedback)
			if errors.Is(err, errWorkflow) {
				reason = "The accepted report or its appointed project owner is unavailable."
			} else if err != nil {
				httpFailure(w, err)
				return
			}

			if reason == "" {
				_, err := acceptedFeedbackProvider(tx, question.Sender)
				if errors.Is(err, errWorkflow) {
					reason = err.Error()
				} else if err != nil {
					httpFailure(w, err)
					return
				}
			}
		}
		if reason != "" {
			answerable := false
			question.Answerable = &answerable
			question.UnavailableReason = reason
		}
		_, _, _, question.Choice, err = readProductChoice(tx, question.MessageID)
		if err != nil {
			httpFailure(w, err)
			return
		}
		question.Attachments, err = operatorVisibleMessageAttachments(tx, question.MessageID)
		if err != nil {
			httpFailure(w, err)
			return
		}
		visible = append(visible, question)
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, visible)
}

func selectedProductOptions(choice *runtimeapi.ProductChoice, ids []string) ([]string, []string, error) {
	if len(ids) < choice.MinSelections || len(ids) > choice.MaxSelections {
		return nil, nil, fmt.Errorf("%w: choose between %d and %d offered options", errInvalid, choice.MinSelections, choice.MaxSelections)
	}
	names, canonical := make([]string, 0, len(ids)), make([]string, 0, len(ids))
	for _, option := range choice.Options {
		if slices.Contains(ids, option.ID) {
			canonical = append(canonical, option.ID)
			names = append(names, option.Label)
		}
	}
	if len(canonical) != len(ids) {
		return nil, nil, fmt.Errorf("%w: choices must be distinct IDs from this card", errInvalid)
	}
	return canonical, names, nil
}

func (s *Service) chooseProductOptions(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SelectedIDs []string `json:"selected_ids"`
		Note        string   `json:"note"`
	}
	if err := requestJSON(w, r, &input); err != nil {
		httpFailure(w, err)
		return
	}
	input.Note = strings.TrimSpace(input.Note)
	if len(input.Note) > 4096 || !utf8.ValidString(input.Note) || strings.ContainsRune(input.Note, 0) {
		httpFailure(w, errInvalid)
		return
	}
	id := r.PathValue("id")
	if !clientID.MatchString(id) {
		httpFailure(w, errInvalid)
		return
	}
	type receipt struct {
		ID       string                    `json:"id"`
		AnswerID string                    `json:"answer_id"`
		Choice   *runtimeapi.ProductChoice `json:"choice"`
	}
	out := receipt{ID: id}
	err := s.write(func(tx *sql.Tx) error {
		origin, prior, note, choice, err := readProductChoice(tx, id)
		if err != nil {
			return err
		}
		if choice == nil {
			return errAbsent
		}

		chosen, labels, err := selectedProductOptions(choice, input.SelectedIDs)
		if err != nil {
			return err
		}
		if prior != "" {
			if !slices.Equal(chosen, choice.SelectedIDs) || input.Note != note {
				return errConflict
			}
			out.AnswerID, out.Choice = prior, choice
			return nil
		}
		var project, task string
		err = tx.QueryRow(`SELECT COALESCE(project_id,''),COALESCE(task_id,'') FROM messages
		WHERE id=? AND sender='root' AND recipient='operator' AND role='root' AND room_id='dm:operator:root'
		AND (project_id IS NULL OR EXISTS(SELECT 1 FROM projects p WHERE p.id=messages.project_id AND p.stopped=0))`, id).Scan(&project, &task)
		if errors.Is(err, sql.ErrNoRows) {
			return errConflict
		}
		if err != nil {
			return err
		}
		out.AnswerID, out.Choice = newID(), choice
		choice.SelectedIDs = chosen
		var body strings.Builder
		fmt.Fprintf(&body, "Operator selected options for product question %s:", id)
		for i, option := range chosen {
			fmt.Fprintf(&body, "\n- %s (%s)", labels[i], option)
		}
		if input.Note != "" {
			fmt.Fprintf(&body, "\n\nOperator note: %s", input.Note)
		}
		if err = addMessage(tx, out.AnswerID, operator, root, "operator", body.String(), project, task); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", out.AnswerID, id); err != nil {
			return err
		}
		for _, option := range chosen {
			if _, err = tx.Exec("INSERT INTO product_choice_selections(origin_id,option_id) VALUES(?,?)", origin, option); err != nil {
				return err
			}
		}
		if _, err = tx.Exec("UPDATE product_choice_cards SET answer_id=?,note=? WHERE origin_id=? AND answer_id IS NULL", out.AnswerID, input.Note, origin); err != nil {
			return err
		}
		if handled, err := s.routeAcceptedFeedbackChoice(tx, id, out.AnswerID, project); handled || err != nil {
			return err
		}
		if handled, err := s.relayProjectReportChoiceAnswer(tx, id, out.AnswerID, project, task); handled || err != nil {
			return err
		}
		if origin != id {
			handled, queued, err := s.routeProductQuestionAnswer(tx, out.AnswerID, id, false)
			if err != nil {
				return err
			}
			if !handled || !queued {
				return errConflict
			}
			return nil
		}
		manager, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		var question string
		if err = tx.QueryRow("SELECT text FROM messages WHERE id=?", id).Scan(&question); err != nil {
			return err
		}
		req := runtimeapi.Request{
			ID: newID(), AgentID: root, Role: "root", Kind: runtimeapi.RootProductChoiceAnswerKind,
			ProjectID: project, Workspace: s.workspace("_root"), Model: manager.Model, Effort: manager.Effort,
			Context:      []runtimeapi.Message{{ID: id, Sender: root, Role: "root", Text: question}, {ID: out.AnswerID, Sender: operator, Role: "operator", Text: body.String()}},
			Instructions: "Acknowledge this exact informational choice in plain text. The selection grants no new execution authority. No actions, files, tools or downstream work.",
		}
		return insertQueuedJob(tx, req, out.AnswerID)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, out)
}

func (s *Service) requestRootProductChoice(tx *sql.Tx, j job, a runtimeapi.Action) error {
	if j.Agent != root || j.Request.Role != "root" || j.Kind != "operator_message" || j.Task != "" ||
		j.Request.RootFileHandoffProject != "" || j.Request.IsolatedOperatorIntake || j.Request.CorrectionPreapplyReport ||
		j.Request.LocalHoldSupervisor || !runtimeapi.RootProductChoiceShape(a) || len(a.Title) > 160 || len(a.Body) > 8192 ||
		strings.ContainsAny(a.Title, "\r\n\x00") || (j.Project != "" && a.Project != j.Project) {
		return workItemPlanning("a Root choice requires an ordinary current operator conversation and a plain title and question")
	}
	if err := validateProductChoice(a.ProductChoice); err != nil {
		return err
	}
	var current bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.sender='operator' AND m.recipient='root'
	   AND m.role='operator' AND m.room_id='dm:operator:root')
	   AND (?='' OR EXISTS(SELECT 1 FROM projects p WHERE p.id=? AND p.stopped=0))`, j.Source, a.Project, a.Project).Scan(&current); err != nil {
		return err
	}
	if !current {
		return workItemPlanning("the Root choice source or project is unavailable")
	}
	id := newID()
	if err := addMessage(tx, id, root, operator, "root", strings.TrimSpace(a.Title)+"\n\n"+strings.TrimSpace(a.Body), a.Project, ""); err != nil {
		return err
	}
	return persistProductChoice(tx, id, id, a.ProductChoice)
}

func (s *Service) applyRootProductChoiceAnswer(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if j.Agent != root || len(j.Request.Context) != 2 || len(result.Actions) != 0 ||
		len(result.Attachments) != 0 || len(files) != 0 || strings.TrimSpace(result.Text) == "" {
		return workItemPlanning("a Root choice answer only permits an informational text acknowledgment")
	}
	var exact bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM product_choice_cards c
		JOIN messages shown ON shown.id=c.message_id AND shown.sender='root' AND shown.recipient='operator' AND shown.role='root' AND shown.room_id='dm:operator:root'
		JOIN messages answer ON answer.id=c.answer_id AND answer.sender='operator' AND answer.recipient='root' AND answer.role='operator' AND answer.room_id=shown.room_id
		JOIN message_replies edge ON edge.message_id=answer.id AND edge.parent_id=shown.id
		WHERE c.origin_id=shown.id AND shown.id=? AND answer.id=? AND COALESCE(shown.project_id,'')=?
		AND answer.project_id IS shown.project_id)`, j.Request.Context[0].ID, j.Source, j.Project).Scan(&exact); err != nil {
		return err
	}
	if !exact || j.Request.Context[1].ID != j.Source {
		return workItemPlanning("the authenticated Root choice answer no longer matches")
	}
	return addMessage(tx, newID(), root, operator, "root", result.Text, j.Project, "")
}
