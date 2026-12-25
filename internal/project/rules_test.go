package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func rulesOf(t *testing.T, f *chatFixture) []string {
	t.Helper()
	rules, err := f.cfg.Store.Rules(t.Context(), f.state.ProjectID)
	handled(t, err)
	var texts []string
	for _, rule := range rules {
		texts = append(texts, rule.Text)
	}
	return texts
}

// What the customer decided for the whole project comes with every worker's
// work, in words, and so do its requirements. It doesn't depend on what the
// Lead writes into a goal.
func TestTheRulesComeWithTheWork(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.state.Requirements = []requirement{{ID: "r1", Text: "It takes input."}, {ID: "r2", Text: "It refuses wrong input."}}
	handled(t, f.save(t.Context(), f.state))
	_, err := f.cfg.Store.SetRule(t.Context(), f.state.ProjectID, "", "The buttons are teal.")
	handled(t, err)
	runEngine(t, f.Engine)
	f.waitFor("both workers and the Lead", func() bool { return len(f.workers) == 2 && len(f.lead) == 1 })
	f.mu.Lock()
	defer f.mu.Unlock()
	for part, prompt := range f.workers {
		if !strings.Contains(prompt, "\n- The buttons are teal.") || !strings.Contains(prompt, "\n- r1: It takes input.") && !strings.Contains(prompt, "\n- r2: It refuses wrong input.") {
			t.Errorf("%s doesn't know what holds: %s", part, prompt)
		}
	}
	if !strings.Contains(f.lead[0], "New rule: The buttons are teal.") || !strings.Contains(f.lead[0], "rule1: The buttons are teal.") {
		t.Errorf("the Lead didn't hear of the customer's rule: %s", f.lead[0])
	}
}

// The Lead's rule for the customer's word replaces the earlier one, and the
// workers at work hear of it without a message of the Lead's.
func TestTheLeadChangesARule(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	_, err := f.cfg.Store.SetRule(t.Context(), f.state.ProjectID, "", "The buttons are blue.")
	handled(t, err)
	f.state.Assumptions = []string{"Blue is the brand's colour."}
	worker, lead := &recordedSteer{}, &recordedSteer{}
	leave := []func(){f.listen(&seat{member: f.worker("p-main"), channelID: f.state.ChannelID}, worker), f.listen(f.takeLead(f.state), lead)}
	note := noteID("Blue is the brand's colour.")
	out := leadTurn{Rules: []string{"The buttons are teal."}, Dropped: []string{"rule1", note}}
	handled(t, f.validateNotes(t.Context(), f.state, &out))
	handled(t, f.keepRules(t.Context(), f.state, &out))
	for _, done := range leave {
		done()
	}
	if got := rulesOf(t, f); !slices.Equal(got, []string{"The buttons are teal."}) {
		t.Fatalf("the rules are %q", got)
	}
	if len(worker.inputs) != 1 || !strings.Contains(worker.inputs[0], "No longer a rule: The buttons are blue.\nNew rule: The buttons are teal.") {
		t.Errorf("the worker heard %q", worker.inputs)
	}
	if len(lead.inputs) != 0 {
		t.Errorf("the Lead was told what it did itself: %q", lead.inputs)
	}
	if len(out.Rules) != 0 || !slices.Equal(out.Dropped, []string{note}) {
		t.Errorf("left for the notes: %q %q", out.Rules, out.Dropped)
	}
}

func TestTheRulesStayShort(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	var many []string
	for i := range mostRules {
		many = append(many, fmt.Sprintf("Rule number %d.", i))
	}
	_, err := f.cfg.Store.ChangeRules(t.Context(), f.state.ProjectID, nil, many)
	handled(t, err)
	for want, out := range map[string]leadTurn{
		"at most 40":     {Rules: []string{"One more."}},
		"at most 300":    {Rules: []string{strings.Repeat("long ", 80)}, Dropped: []string{"rule1"}},
		"have no rule99": {Dropped: []string{"rule99"}},
		"":               {Rules: []string{"One more."}, Dropped: []string{"rule1"}},
	} {
		err := f.validateNotes(t.Context(), f.state, &out)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

// The news waits for the worker's next step, and the talk that brought it is
// over by then.
func TestARuleFromTheChatReachesAWorkerThatThinks(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.answer = func(string) leadTurn {
		return leadTurn{Replies: []reply{{Text: "Teal from now on."}}, Rules: []string{"The buttons are teal."}}
	}
	worker := &deafSteer{awake: make(chan struct{}), heard: make(chan string, 9)}
	runEngine(t, f.Engine)
	f.waitFor("the workers", func() bool { return len(f.workers) == 2 })
	defer f.listen(&seat{member: "worker:thinking", channelID: f.state.ChannelID}, worker)()
	f.send("All buttons teal from now on.", "")
	waitFor(t, "the Lead's answer", func() bool { return strings.Contains(f.read(), "Teal from now on.") && len(f.waiting()) == 0 })
	time.Sleep(50 * time.Millisecond) // the talk ends
	close(worker.awake)
	select {
	case heard := <-worker.heard:
		if !strings.Contains(heard, "New rule: The buttons are teal.") {
			t.Fatalf("the worker heard %q", heard)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never heard of the rule")
	}
}

func TestTheCustomersRuleWakesTheLead(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.state.Control = "pause"
	handled(t, f.save(t.Context(), f.state))
	runEngine(t, f.Engine)
	time.Sleep(50 * time.Millisecond) // it rests
	message, err := f.cfg.Store.SetRule(t.Context(), f.state.ProjectID, "", "The buttons are teal.")
	handled(t, err)
	f.RulesChanged(t.Context(), message.ChannelID, message.Text)
	f.waitFor("the Lead", func() bool { return len(f.lead) == 1 })
}

// While the Reviewer tries a part, its worker has no turn that could hear of
// a change. Both read it in their next one.
func TestARuleChangedDuringAReviewHoldsForTheFix(t *testing.T) {
	var m *reviewedMilestone
	m = newReviewedMilestone(t, func(look int, _ string) (finding, error) {
		if look == 1 {
			_, err := m.engine.cfg.Store.ChangeRules(t.Context(), m.state.ProjectID, nil, []string{"The page is teal."})
			return finding{Tried: "Opened it.", Message: "The page is empty."}, err
		}
		return finding{Tried: "Opened it again."}, nil
	})
	m.run(t)
	const rule = "\n- The page is teal."
	if len(m.looks) != 2 || strings.Contains(m.looks[0], rule) || !strings.Contains(m.looks[1], rule) {
		t.Errorf("the Reviewer reads: %q", m.looks)
	}
	if len(m.turns) != 2 || strings.Contains(m.turns[0], rule) || !strings.Contains(m.turns[1], rule) {
		t.Errorf("the worker reads: %q", m.turns)
	}
}

// The project's rules hold for a merge conflict like for any other work.
func TestWhoResolvesAConflictKnowsTheRules(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	if _, err := f.cfg.Store.ChangeRules(t.Context(), f.state.ProjectID, nil, []string{"Prices are in euros."}); err != nil {
		t.Fatal(err)
	}
	var asked string
	_, _ = f.resolveConflicts(t.Context(), f.state, scriptedChannel(func(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
		asked = turn.Input
		return nil, errors.New("enough")
	}), workspace.Integration{Conflicts: []string{"prices.txt"}}, "Preserve both parts.", "Prices")
	if !strings.Contains(asked, "prices.txt") || !strings.Contains(asked, "Prices are in euros.") {
		t.Fatalf("asked: %q", asked)
	}
}
