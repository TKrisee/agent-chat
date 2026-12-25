package project

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestOwnSkillAsksOnceAndLetsOtherPartsRun(t *testing.T) {
	for _, decision := range []string{"allow", "deny", "deleted", "unreadable"} {
		t.Run(decision, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir() // where personal skills live
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			const name = "personal-fixture"
			source := filepath.Join(home, ".agents", "skills", name)
			if err := os.MkdirAll(source, 0o700); err != nil {
				t.Fatal(err)
			}
			gittest.Write(t, source, "SKILL.md", "---\nname: "+name+"\ndescription: Fixture only\n---\n\noriginal content\n")
			e, state, filename := checkedDelivery(t)
			if note := e.personalSkillPlanningNote(); !strings.Contains(note, name) || strings.Contains(note, source) || strings.Contains(note, "original content") {
				t.Fatalf("planning should see personal names without paths or contents: %s", note)
			}
			dependent, independent := state.Plan.Parts[0], state.Plan.Parts[1]
			dependent.Skills, dependent.Narrow = []string{name}, true
			independent.Check.Command, independent.Narrow = "test -s independent.txt", true
			secondDependent := dependent
			secondDependent.ID = "p-another-dependent"
			freshRun(e, state, dependent, independent, secondDependent)
			opens := 0
			e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": connectorFixture(&opens)}}
			if err := e.projectPlan(ctx, state); err != nil {
				t.Fatal(err)
			}
			if err := e.runParts(ctx, state, "fixture context"); err != nil ||
				opens != 1 || state.Completed[independent.ID].Check.TreeID == "" || state.Attempts[dependent.ID].Path != "" {
				t.Fatalf("only independent work should run before approval: %v", err)
			}
			db := e.cfg.Store
			cards, err := db.OpenQuestions(ctx, state.ChannelID)
			if err != nil || len(cards) != 1 {
				t.Fatalf("expected one permission for both dependent parts: %d %v", len(cards), err)
			}
			card := cards[0]
			if q := card.Card.QuestionCard; q.Question != "An agent wants to use your own skill "+name+". Allow it?" || q.Permission.Kind != "skillImport" ||
				len(q.Options) != 2 || q.Options[0].Label != "Allow" || q.Options[1].Label != "Deny" {
				t.Fatalf("wanted the one-press skill card on the access flow: %+v", q)
			}
			if !slices.Equal(state.Wait.Payload.Parts, []string{dependent.ID, secondDependent.ID}) {
				t.Fatalf("both parts using the skill should wait for the card: %v", state.Wait.Payload.Parts)
			}
			if _, err := db.QueueAnswer(ctx, card.ID, "typed", "Allow", ""); !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("typed grant could be queued: %v", err)
			}
			if !e.parked(ctx, state) {
				t.Fatal("the open skill card should hold the project")
			}
			if err := e.save(ctx, state); err != nil {
				t.Fatal(err)
			}
			db, state = restart(t, e, filename, state.ChannelID)
			option := "allow_permission"
			if decision == "deny" {
				option = "decline_permission"
			}
			if decision == "unreadable" {
				if err := os.Symlink(home, filepath.Join(source, "folder")); err != nil {
					t.Skip("no symbolic links here")
				}
			}
			if decision == "deleted" {
				if err := os.RemoveAll(source); err != nil {
					t.Fatal(err)
				}
			}
			answer, err := db.QueueAnswer(ctx, card.ID, "button", "", option)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.answerCard(ctx, state, answer); err != nil || e.parked(ctx, state) {
				t.Fatalf("the decision did not release dependent work: %v", err)
			}
			if err := e.offerPersonalSkills(ctx, state); err != nil || state.Wait.asks() {
				t.Fatalf("the answered skill was requested again: %+v %v", state.Wait, err)
			}
			settled, err := e.settlePartSkills(ctx, state, state.Plan.Parts[0])
			if err != nil {
				t.Fatal(err)
			}
			if used := slices.Contains(settled.Skills, name); used != (decision == "allow") {
				t.Fatalf("the part uses the skill: %v", used)
			}
			if found, _ := e.cfg.Skills.Pick([]string{name}); (len(found) == 1) != (decision == "allow") {
				t.Fatalf("the library has %+v", found)
			}
		})
	}
}
