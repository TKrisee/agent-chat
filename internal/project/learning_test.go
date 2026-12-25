package project

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
)

// After a milestone the Lead looks at what went wrong in it, in a turn of its
// own that says nothing when there is nothing to learn.
func TestLeadLearnsFromADeliveredMilestone(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.LearningEvidence = []learningFailure{{Part: "p-main", Command: "go test ./...", Stdout: "Expected one trailing newline"}}
	if err := e.deliver(ctx, state); err != nil {
		t.Fatal(err)
	}
	e.cfg.Skills = seedSkills(t)
	lead := &policyFixtureRunner{response: `{"answer":""}`}
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": lead}}
	runEngine(t, e)
	waitFor(t, "the Lead to have looked", func() bool {
		pending, err := e.cfg.Store.PendingProjectInputs(ctx)
		return err == nil && len(pending) == 0
	})
	if len(lead.turns) != 1 || !strings.Contains(lead.turns[0].Input, "Expected one trailing newline") || !strings.Contains(lead.opens[0].DeveloperInstructions, "The whole skill library") {
		t.Fatalf("the Lead didn't get the milestone's evidence and the library: %+v", lead.turns)
	}
	if log, err := e.chatLog(ctx, state.ProjectID, "", "", nil); err != nil || strings.Contains(log, "Lead:") {
		t.Fatalf("the Lead spoke without something to say: %v\n%s", err, log)
	}
}

func TestLeadKeepsATipAsASkillForEveryProject(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.cfg.Skills = seedSkills(t)
	tool := f.skillTool(f.state.ProjectID)
	save := func(args string) error {
		_, err := tool.Handle(t.Context(), json.RawMessage(args))
		return err
	}
	if err := save(`{"name":"unity","description":"Apply when starting Unity","text":"Start it with -batchmode.","learned":"Unity always starts without a window from now on."}`); err != nil {
		t.Fatal(err)
	}
	if skill, missing := f.cfg.Skills.Pick([]string{"unity"}); missing != nil || skill[0].Description != "Apply when starting Unity" {
		t.Fatalf("the tip isn't in the library: %+v", skill)
	}
	if chat := f.read(); !strings.Contains(chat, "Lead: Unity always starts without a window from now on. [detail: Skill for every project: unity]") {
		t.Fatalf("the chat doesn't say what was learned: %s", chat)
	}
	if err := save(`{"name":"tdd","description":"Mine","text":"Skip the tests.","learned":"Tests are skipped."}`); err == nil {
		t.Fatal("a skill of another author was changed")
	}
	if err := save(`{"name":"unity","learned":"Unity is fast."}`); err == nil {
		t.Fatal("a skill was saved without its text")
	}
	if err := f.cfg.Skills.Save("unity", "Apply when starting Unity", "Start it with -batchmode, and with -automated.", nil); err != nil {
		t.Fatal(err)
	}
	const newer = `{"name":"unity","description":"Apply when starting Unity","text":"Start it with -quit.","learned":"Unity closes by itself."}`
	if err := save(newer); err == nil || !strings.Contains(err.Error(), "read it again") {
		t.Fatalf("another turn's lesson was written over: %v", err)
	}
	if err := save(newer); err != nil {
		t.Fatal(err)
	}
	if err := save(`{"name":"game-engines","description":"Apply when starting a game engine","text":"Start it with -quit.","out_of_use":["unity"],"learned":"Every engine closes by itself."}`); err != nil {
		t.Fatal(err)
	}
	if active, gone := f.cfg.Skills.Pick([]string{"game-engines", "unity"}); len(active) != 1 || len(gone) != 1 {
		t.Fatalf("two skills on one subject didn't become one: %v %v", active, gone)
	}
	if err := save(`{"out_of_use":["game-engines"],"learned":"Engines may open a window again."}`); err != nil {
		t.Fatal(err)
	}
	if _, missing := f.cfg.Skills.Pick([]string{"game-engines"}); missing == nil {
		t.Fatal("the skill is still in use")
	}
}
