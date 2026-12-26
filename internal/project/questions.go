package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

func isAnswer(message store.Message) bool {
	return message.Action != nil && message.Action.Kind == "answer"
}

func validateQuestions(questions []question, current plan) error {
	seen := make(map[string]bool, len(questions))
	for i, question := range questions {
		text := strings.TrimSpace(question.Text)
		if text == "" || seen[text] {
			return fmt.Errorf("questions[%d].text must be distinct and nonblank", i)
		}
		if !question.Blocking && absent(question.Assumption) {
			return fmt.Errorf("questions[%d].assumption must state how work continues while awaiting an answer", i)
		}
		for _, id := range question.Parts {
			if !slices.ContainsFunc(current.Parts, func(part partSpec) bool { return part.ID == id }) {
				return fmt.Errorf("questions[%d].parts names %q, which isn't a part of the plan", i, id)
			}
		}
		seen[text] = true
	}
	return nil
}

// hasOpenQuestion reports whether open cards in the project's chat hold up
// all the work that is left. One that names the parts it is about holds only
// those. An unreadable store counts as waiting.
func (e *Engine) hasOpenQuestion(ctx context.Context, s *projectState) bool {
	held, all := e.heldParts(ctx, s)
	if all || len(held) == 0 {
		return all
	}
	return !slices.ContainsFunc(readyParts(s.Plan, s.Completed), func(part partSpec) bool { return !slices.Contains(held, part.ID) })
}

// heldParts lists the unfinished parts that wait for another part, or for the
// answer to an open question or access card. all means that one holds the
// whole project.
// Questions are read from the store, their only record; an access card holds
// something only while it is the project's wait.
func (e *Engine) heldParts(ctx context.Context, s *projectState) (held []string, all bool) {
	cards, err := e.cfg.Store.OpenQuestions(ctx, s.ChannelID)
	if err != nil {
		return nil, true
	}
	var waiting [][]string
	if s.Wait.asks() {
		waiting = append(waiting, s.Wait.Payload.Parts)
		if later := s.Wait.Payload.Later; len(later) != 0 {
			waiting = append(waiting, later)
		}
	}
	for _, card := range cards {
		if card.Card.Blocking && card.Card.Answered == "" && card.Card.Permission == nil {
			waiting = append(waiting, card.Card.WaitingParts)
		}
	}
	for _, parts := range waiting {
		if len(parts) == 0 {
			return nil, true
		}
		for _, part := range s.Plan.Parts {
			if _, done := s.Completed[part.ID]; !done && slices.Contains(parts, part.ID) {
				held = append(held, part.ID)
			}
		}
	}
	waits, err := e.waits(ctx, s)
	if err != nil || len(waits) == 0 {
		return held, err != nil
	}
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return nil, true
	}
	for id := range waits {
		worker := workerID(store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, id))
		if s.canWait(waits, id, cards) && !slices.ContainsFunc(pending, func(m store.Message) bool { return m.TargetMemberID == worker && !isNonWorkInput(m) }) {
			held = append(held, id)
		}
	}
	return held, false
}

// waits is what the unfinished parts wait for, both by ID.
func (e *Engine) waits(ctx context.Context, s *projectState) (map[string]string, error) {
	waits := map[string]string{}
	stored, err := e.cfg.Store.PartWaits(ctx, s.ProjectID, s.Plan.Milestone.Number)
	for _, part := range s.Plan.Parts {
		on := stored[store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID)]
		if _, done := s.Completed[part.ID]; on != "" && !done {
			waits[part.ID] = on
		}
	}
	return waits, err
}

// canWait reports whether what a part waits for can still come: the answer to
// an open question, or an unfinished part that doesn't itself need this one.
// A message to its worker ends the wait too.
func (s *projectState) canWait(waits map[string]string, id string, open []store.Message) bool {
	on := waits[id]
	if slices.ContainsFunc(open, func(card store.Message) bool { return card.ID == on }) {
		return true
	}
	if _, done := s.Completed[on]; done || s.Plan.part(on).ID == "" {
		return false
	}
	needs := []string{on}
	for i := 0; i < len(needs); i++ {
		if _, done := s.Completed[needs[i]]; done {
			continue
		}
		for _, next := range append(slices.Clone(s.Plan.part(needs[i]).Dependencies), waits[needs[i]]) {
			if !slices.Contains(needs, next) {
				needs = append(needs, next)
			}
		}
	}
	return !slices.Contains(needs, id)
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
			continuing = "The work waits for this."
			if len(question.Parts) != 0 {
				continuing = "Only the work that depends on this waits."
			}
		}
		if assumption != "" && !question.Blocking {
			s.assume(assumption)
		}
		_, err := e.cfg.Store.SaveQuestion(ctx, store.QuestionInput{
			ChannelID: s.ChannelID, ClientID: key,
			Question: question.Text, Assumption: assumption, Continuing: continuing, Blocking: question.Blocking,
			Setup: question.Setup, Options: questionOptions(question.Options), WaitingParts: question.Parts, Replaces: s.Starting,
		})
		if err != nil {
			return err
		}
	}
	if e.hasOpenQuestion(ctx, s) {
		return e.showQuestion(ctx, s)
	}
	return nil
}

// showQuestion shows that the project waits for the customer's answer, or for
// their Start.
func (e *Engine) showQuestion(ctx context.Context, s *projectState) error {
	cards, err := e.cfg.Store.OpenQuestions(ctx, s.ChannelID)
	text := "Waiting for your answer"
	if slices.ContainsFunc(cards, func(card store.Message) bool { return card.Card.Start != nil }) {
		text = "Ready to start"
	}
	return errors.Join(err, e.progress(ctx, s, "waiting", text))
}

// answers are the agents' questions the operator answered so far.
func (e *Engine) answers(ctx context.Context, s *projectState) ([]string, error) {
	cards, err := e.cfg.Store.Answers(ctx, s.ProjectID)
	out := make([]string, len(cards))
	for i, card := range cards {
		out[i] = fmt.Sprintf("Answer to %q: %s", card.Question, card.Answered)
		for _, option := range card.Options {
			if option.Label == card.Answered && option.Detail != "" {
				out[i] += " (" + option.Detail + ")"
			}
		}
	}
	return out, err
}

// assume adds to what the project takes as settled.
func (s *projectState) assume(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keepNotes(leadTurn{Assumptions: []string{text}})
}

// keepNotes takes a Lead turn's notes and drops the ones it takes back. One
// said again counts as the latest. The caller holds the state's lock.
func (s *projectState) keepNotes(out leadTurn) {
	kept := slices.DeleteFunc(slices.Clone(s.Assumptions), func(text string) bool {
		return slices.Contains(out.Dropped, noteID(text)) || slices.Contains(out.Assumptions, text)
	})
	s.Assumptions = append(kept, out.Assumptions...)
}

// answerCard applies the answer to a card of the app: the start card, a project
// setting, or files the operator left uncommitted. The Lead's own questions
// are answered in the chat.
func (e *Engine) answerCard(ctx context.Context, s *projectState, message store.Message) error {
	cause := e.applyAnswer(ctx, s, message)
	if cause == nil || ctx.Err() != nil {
		return cause
	}
	switch wait, err := e.waitOn(ctx, s, cause); {
	case wait == waitPaused && s.until().IsZero():
		// A provider wait with no known reset holds the answer until Resume.
		return errors.Join(cause, err)
	case wait != "":
		return err
	}
	return cause
}

func (e *Engine) applyAnswer(ctx context.Context, s *projectState, message store.Message) error {
	if err := e.showWait(ctx, s); err != nil {
		return err
	}
	if s.Wait.asks() && message.Action.SourceMessageID == s.Wait.CardID {
		return e.answerPermissionQuestion(ctx, s, message, s.Wait)
	}
	card, err := e.cfg.Store.Message(ctx, message.Action.SourceMessageID)
	if err == nil && s.Starting && card.Card.Start != nil && (card.Card.Answered == "" || card.Card.AnswerMessageID == message.ID) {
		return e.answerStart(ctx, s, message)
	}
	if err == nil {
		card, err = e.cfg.Store.ResolveQuestion(ctx, card.ID, message.ID)
	}
	if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrNotFound) {
		if err := e.post(ctx, s, "That card has changed since. Please look at the newest one, or write in the chat."); err != nil {
			return err
		}
		return e.save(ctx, s, message.ID)
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(card.ClientID, operatorChangesPrefix) {
		return e.acceptOperatorChangesAnswer(ctx, s, card, message)
	}
	// An access card from an earlier wait: the store applied the answer.
	return e.save(ctx, s, message.ID)
}
