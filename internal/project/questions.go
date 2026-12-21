package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

func isAnswer(message store.Message) bool {
	return message.Action != nil && message.Action.Kind == "answer"
}

func validateQuestions(questions []question) error {
	seen := make(map[string]bool, len(questions))
	for i, question := range questions {
		text := strings.TrimSpace(question.Text)
		if text == "" || seen[text] {
			return fmt.Errorf("questions[%d].text must be distinct and nonblank", i)
		}
		if !question.Blocking && absent(question.Assumption) {
			return fmt.Errorf("questions[%d].assumption must state how work continues while awaiting an answer", i)
		}
		seen[text] = true
	}
	return nil
}

func hasOpenQuestion(s *projectState) bool {
	for _, blocking := range s.Questions {
		if blocking {
			return true
		}
	}
	return false
}

func (e *Engine) saveQuestions(ctx context.Context, s *projectState, questions []question, source string) error {
	for _, question := range questions {
		key := "question-" + safeID(source+"\n"+question.Text)
		assumption := ""
		if question.Assumption != nil {
			assumption = *question.Assumption
		}
		continuing := "Work can continue while we wait."
		if question.Blocking {
			continuing = "Work will continue when this is answered."
		}
		if assumption != "" && !question.Blocking && !slices.Contains(s.Assumptions, assumption) {
			s.Assumptions = append(s.Assumptions, assumption)
		}
		var ticket string
		var options []store.QuestionOption
		if question.RequestHome && strings.HasPrefix(source, "mechanical:") {
			var err error
			ticket, err = e.cfg.Store.HomeCheckFailure(ctx, s.RequesterID, s.ProjectID, s.Plan.Revision)
			if err != nil {
				return err
			}
			key = "home-" + ticket
			question.Text = "Allow this project's checks and workers to use your home folder? Project code can read your files and other CLI sign-ins. " + question.Text
			question.Blocking = true
			options = []store.QuestionOption{{ID: "allow_project_home", Label: "Allow home access"}, {ID: "keep_private_home", Label: "Keep private home"}}
		}
		card, err := e.cfg.Store.SaveQuestion(ctx, s.RequesterID, store.QuestionInput{
			HomePermissionTicket: ticket, Options: options,
			ChannelID: s.ChannelID, RequesterID: s.RequesterID, ClientID: key,
			Question: question.Text, Assumption: assumption, Continuing: continuing, Blocking: question.Blocking,
		})
		if err != nil {
			return err
		}
		if card.Card != nil && card.Card.QuestionCard != nil && card.Card.QuestionCard.AnswerMessageID == "" {
			if s.Questions == nil {
				s.Questions = make(map[string]bool)
			}
			s.Questions[card.ID] = question.Blocking
		}
	}
	if hasOpenQuestion(s) {
		s.Parked = true
		return e.progress(ctx, s, "waiting", "Waiting for your answer")
	}
	return nil
}

func (e *Engine) reconcileQuestions(ctx context.Context, s *projectState) error {
	cards, err := e.cfg.Store.OpenQuestions(ctx, s.RequesterID, s.ChannelID)
	if err != nil {
		return err
	}
	for _, card := range cards {
		question := card.Card.QuestionCard
		if s.Questions == nil {
			s.Questions = make(map[string]bool)
		}
		s.Questions[card.ID] = question.Blocking
		if question.Assumption != "" && !question.Blocking && !slices.Contains(s.Assumptions, question.Assumption) {
			s.Assumptions = append(s.Assumptions, question.Assumption)
		}
	}
	return nil
}

func (e *Engine) answer(ctx context.Context, s *projectState, message store.Message) error {
	if err := e.reconcileQuestions(ctx, s); err != nil {
		return err
	}
	card, err := e.cfg.Store.ResolveQuestion(ctx, message.Author.ID, message.Action.SourceMessageID, message.ID)
	if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrNotFound) {
		if err := e.post(ctx, s, "That answer could not be applied. Send any correction in the project chat."); err != nil {
			return err
		}
		return e.save(ctx, s, message.ID)
	}
	if err != nil {
		return err
	}
	question := card.Card.QuestionCard
	if question.HomePermissionTicket != "" && question.Answered != "Allow home access" {
		delete(s.Questions, card.ID)
		s.Parked = true
		if !hasOpenQuestion(s) && s.Control == "" && s.Quarantine == "" {
			if err := e.progress(ctx, s, "paused", "Home access was not granted. Resume when ready."); err != nil {
				return err
			}
		}
		return e.save(ctx, s, message.ID)
	}

	answer := strings.TrimSpace(message.Text)
	for _, option := range question.Options {
		if option.ID == message.Action.OptionID {
			answer = option.Label + ". " + option.Detail
			break
		}
	}
	message.Text = fmt.Sprintf("Answer to %q: %s", question.Question, answer)
	if _, known := s.Questions[card.ID]; known {
		delete(s.Questions, card.ID)
		s.Assumptions = append(s.Assumptions, message.Text)
		if question.Blocking && !hasOpenQuestion(s) && s.Control == "" && s.Quarantine == "" && s.Hold != "target" {
			s.Parked = false
			if s.Delivery != nil {
				s.Hold = "input"
				s.Parked = true
			}
		}
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	if hasOpenQuestion(s) || s.Control != "" || s.Quarantine != "" {
		return e.save(ctx, s, message.ID)
	}
	if question.HomePermissionTicket != "" && question.Answered == "Allow home access" {
		return e.save(ctx, s, message.ID)
	}
	return e.followUp(ctx, s, message)
}
