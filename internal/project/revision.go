package project

import (
	"context"
	"errors"
	"slices"

	"github.com/TKrisee/slop-machine/internal/store"
)

// leadSource names what a Lead turn answered: the key its questions and
// replies are saved under, and the chat messages it read.
type leadSource struct {
	key      string
	messages []store.Message
}

// applyLead saves what a Lead turn decided, the same way after every turn:
// its questions, replies and assumptions and, when it revises the work, the
// revised plan. A plan that comes with an accepting review is the next
// milestone's: it waits for that delivery.
// The turn's messages count as handled once this is saved.
func (e *Engine) applyLead(ctx context.Context, s *projectState, out leadTurn, source leadSource) error {
	if err := e.saveQuestions(ctx, s, out.Questions, source.key); err != nil {
		return err
	}
	if err := e.speak(ctx, s, &out, source.key, source.messages); err != nil {
		return err
	}
	revise := out.Plan != nil && (out.Review == nil || out.Review.Verdict == "rework")
	if revise {
		out.Plan.settleChanges()
	}
	if revise && !s.Done {
		if err := e.stageRevision(ctx, s, *out.Plan); err != nil {
			return err
		}
	}
	card := ""
	s.mu.Lock()
	if revise {
		s.Requirements, s.Roadmap = s.changedRoadmap(out.Roadmap)
		s.Done = false // a follow-up reopens a finished roadmap
		s.Delivery = nil
		applyRevision(s, *out.Plan)
		if asked := operatorMessage(source.messages); asked.ID != "" {
			s.Turns, s.Allowance, s.Repairs, s.Failures = 0, 3*len(s.Plan.Parts)+6, 0, 0
			s.LearningCorrections = append(s.LearningCorrections, learningTail(asked.Text))
		}
		s.resume() // the Lead has planned the work again, which ends a pause
		card = s.dropCard()
	}
	s.keepNotes(out)
	err := e.saveLocked(ctx, s, messageIDs(source.messages)...)
	s.mu.Unlock()
	if err != nil || !revise {
		return err
	}
	open, err := e.cfg.Store.OpenQuestions(ctx, s.ChannelID)
	for _, question := range open {
		if question.ID == card || slices.ContainsFunc(out.Plan.Changes.Cancel, func(id string) bool { return question.Author.ID == workerID(s.partID(id)) }) {
			err = errors.Join(err, e.cfg.Store.CloseQuestion(ctx, question.ID, "No longer needed."))
		}
	}
	if err != nil {
		return err
	}
	return e.projectPlan(ctx, s)
}

// stageRevision takes the parts the Lead cancels out of the combined work,
// before the caller saves the revised plan.
func (e *Engine) stageRevision(ctx context.Context, s *projectState, next plan) error {
	kept := make(map[string]bool, len(next.Changes.Keep))
	for _, id := range next.Changes.Keep {
		kept[id] = true
	}
	_, err := e.lineUp(ctx, s, next, kept)
	return err
}
