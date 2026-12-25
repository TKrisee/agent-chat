package project

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

// mostRules keeps the rules short enough for every agent to read them all.
const mostRules = 40

// rulesText is the project's rules as an agent reads them with its work. The
// Lead gets their IDs, by which it drops them.
func (e *Engine) rulesText(ctx context.Context, projectID string, lead bool) (string, error) {
	rules, err := e.cfg.Store.Rules(ctx, projectID)
	if err != nil || len(rules) == 0 {
		return "", err
	}
	text := "\nThe project's rules, which the customer decided and which hold for all work on it:"
	for _, rule := range rules {
		text += "\n- "
		if lead {
			text += rule.ID + ": "
		}
		text += rule.Text
	}
	return text, nil
}

// validateNotes refuses a Lead turn that drops what isn't there, or that makes
// the rules too long for everyone to read.
func (e *Engine) validateNotes(ctx context.Context, s *projectState, out *leadTurn) error {
	rules, err := e.cfg.Store.Rules(ctx, s.ProjectID)
	if err != nil {
		return err
	}
	left := len(rules) + len(out.Rules)
	unknown := slices.DeleteFunc(slices.Clone(out.Dropped), func(id string) bool {
		if slices.ContainsFunc(rules, func(rule store.Rule) bool { return rule.ID == id }) {
			left--
			return true
		}
		return slices.ContainsFunc(s.Assumptions, func(text string) bool { return noteID(text) == id })
	})
	switch {
	case len(unknown) != 0:
		return fmt.Errorf("assumptions_dropped: the project's rules and Assumptions have no %s", strings.Join(unknown, ", "))
	case slices.ContainsFunc(out.Rules, func(text string) bool { return !store.ValidRule(text) }):
		return fmt.Errorf("rules_added: a rule is one or two sentences, at most 300 characters")
	case len(out.Rules) != 0 && left > mostRules:
		return fmt.Errorf("rules_added: every agent reads all the rules, so there can be at most %d, and this makes %d. Merge some, drop what no longer holds, and keep in assumptions_changed what isn't for everyone", mostRules, left)
	}
	return nil
}

// keepRules makes a Lead turn's rules the project's, and tells the agents at
// work what changed.
func (e *Engine) keepRules(ctx context.Context, s *projectState, out *leadTurn) error {
	var drop, notes []string
	for _, id := range out.Dropped {
		if strings.HasPrefix(id, "rule") {
			drop = append(drop, id)
		} else {
			notes = append(notes, id)
		}
	}
	if len(drop)+len(out.Rules) == 0 {
		return nil
	}
	news, err := e.cfg.Store.ChangeRules(ctx, s.ProjectID, drop, out.Rules)
	if err != nil {
		return err
	}
	out.Dropped, out.Rules = notes, nil
	if news != "" {
		e.RulesChanged(ctx, s.ChannelID, news)
	}
	return nil
}

// RulesChanged tells the agents at work that the project's rules are not the
// ones they got with their work. The Lead changes them itself, or gets the
// app's line about the customer's change, which waits for it. A worker takes
// the news at its next step, when the talk it came from may be over.
func (e *Engine) RulesChanged(ctx context.Context, channelID, news string) {
	ctx = context.WithoutCancel(ctx)
	e.signal()
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	for _, live := range e.live {
		if live.channelID == channelID && live.name != "Lead" {
			live.giving.Go(func() {
				_ = live.steer(ctx, "The project's rules changed:\n"+news+"\n\nGo by that from now on, also for what you have made already. Don't answer this.")
			})
		}
	}
}
