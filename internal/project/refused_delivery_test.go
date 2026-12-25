package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// refusedDelivery is a checked, reviewed milestone that edits the first line
// of Story.md, rewrites Settings.asset and adds Guide.md, not delivered yet.
func refusedDelivery(t *testing.T, decide func(map[string]string) operatorChangesTurn) (*Engine, *projectState, *changesLead) {
	t.Helper()
	ctx := t.Context()
	e, s, lead := operatorChangesFixture(t, decide)
	integrateFiles(t, e.cfg.Workspaces, s.Repository, map[string]string{
		"Story.md": strings.Replace(story, "one", "ONE by the agents", 1), "Settings.asset": "quality: 3\n", "Guide.md": "how to play\n"})
	prepareFolders(t, e, s, leadTurn{Review: &review{Milestone: 1, Revision: 1, Verdict: "accept", Summary: "Story and settings"}, Done: true})
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(checks.Request) {}}
	if err := e.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	return e, s, lead
}

var operatorStory = strings.Replace(story, "nine", "NINE by the operator", 1)

func expectStory(t *testing.T, folder string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(folder, "Story.md"))
	if err != nil || !strings.HasPrefix(string(body), "ONE by the agents\n") || !strings.HasSuffix(string(body), "NINE by the operator\n") {
		t.Fatalf("Story.md lost an edit: %q %v", body, err)
	}
}

// Real work on a delivered file is committed with the operator's Git, the
// milestone is re-applied on top and delivered, and nothing is asked.
func TestRefusedDeliveryCommitsRealWorkAndDelivers(t *testing.T) {
	t.Parallel()
	e, s, lead := refusedDelivery(t, func(byPath map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{byPath["Story.md"]}, Ask: []string{}, CommitMessage: "Write the ending"}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	if err := e.execute(t.Context(), s); err != nil || !s.Done {
		t.Fatalf("not delivered: done=%v err=%v", s.Done, err)
	}
	if len(openCards(t, e, s)) != 0 || lead.turns != 1 {
		t.Fatalf("cards=%d turns=%d", len(openCards(t, e, s)), lead.turns)
	}
	if got := gittest.Git(t, folder, "log", "--format=%s", "-2"); got != s.Plan.Milestone.Title+"\nWrite the ending" {
		t.Fatalf("history: %q", got)
	}
	if status := gittest.Git(t, folder, "status", "--porcelain"); status != "" {
		t.Fatalf("folder not clean: %q", status)
	}
	expectStory(t, folder)
}

// Leftovers are put aside with git stash, the delivery lands, and the stash
// pops back over it.
func TestRefusedDeliveryPutsChurnAsideAndBringsItBack(t *testing.T) {
	t.Parallel()
	e, s, _ := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	if err := e.execute(t.Context(), s); err != nil || !s.Done || len(openCards(t, e, s)) != 0 {
		t.Fatalf("not delivered: done=%v err=%v", s.Done, err)
	}
	if got := gittest.Git(t, folder, "log", "-1", "--format=%s"); got != "Runnable tool" {
		t.Fatalf("tip: %q", got)
	}
	if stashes := gittest.Git(t, folder, "stash", "list"); stashes != "" {
		t.Fatalf("the stash did not pop: %q", stashes)
	}
	if status := gittest.Git(t, folder, "status", "--porcelain"); status != " M Story.md" {
		t.Fatalf("status: %q", status)
	}
	expectStory(t, folder)
}

// When the put-aside files clash with the milestone, Git keeps the stash,
// the folder keeps the delivered files, and one message names the stash.
func TestPutAsideFilesThatClashStayInTheStash(t *testing.T) {
	t.Parallel()
	e, s, _ := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Settings.asset", "quality: 2\n")
	if err := e.execute(t.Context(), s); err != nil || !s.Done {
		t.Fatalf("not delivered: done=%v err=%v", s.Done, err)
	}
	stash := gittest.Git(t, folder, "stash", "list", "--format=%s")
	if !strings.Contains(stash, "Slop Machine: put aside for milestone 1") {
		t.Fatalf("stash: %q", stash)
	}
	if body, _ := os.ReadFile(filepath.Join(folder, "Settings.asset")); string(body) != "quality: 3\n" {
		t.Fatalf("Settings.asset: %q", body)
	}
	if status := gittest.Git(t, folder, "status", "--porcelain"); status != "" {
		t.Fatalf("status: %q", status)
	}
	messages, err := e.cfg.Store.FilterMessages(t.Context(), s.ChannelID, "", false, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(messages, func(m store.Message) bool {
		return strings.Contains(m.Text, "Git keeps them in its stash as “Slop Machine: put aside for milestone 1")
	}) {
		t.Fatal("no message names the stash")
	}
}

// Files the Lead can't judge get the one operator-changes question. Put
// aside stashes them, the delivery lands, and the stash pops back.
func TestUnsureDeliveryFilesAskOnceAndPutAsideDelivers(t *testing.T) {
	t.Parallel()
	e, s, lead := refusedDelivery(t, func(byPath map[string]string) operatorChangesTurn {
		question := "Is the new ending yours to keep?"
		return operatorChangesTurn{Commit: []string{}, Ask: []string{byPath["Story.md"]}, CommitMessage: "Write the ending", Question: &question}
	})
	ctx := t.Context()
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	if err := e.execute(ctx, s); err != nil || s.Done || !e.parked(ctx, s) {
		t.Fatalf("done=%v parked=%v err=%v", s.Done, e.parked(ctx, s), err)
	}
	cards := openCards(t, e, s)
	if len(cards) != 1 {
		t.Fatalf("want one card, got %d", len(cards))
	}
	if question := cards[0].Card.QuestionCard; question.Question != "Is the new ending yours to keep?" || question.Assumption != "Files: Story.md" {
		t.Fatalf("card: %+v", question)
	}
	answerCard(t, e, s, cards[0], "stash")
	if err := e.execute(ctx, s); err != nil || !s.Done {
		t.Fatalf("Put aside did not deliver: done=%v err=%v", s.Done, err)
	}
	if lead.turns != 1 || len(openCards(t, e, s)) != 0 {
		t.Fatalf("turns=%d cards=%d", lead.turns, len(openCards(t, e, s)))
	}
	if stashes := gittest.Git(t, folder, "stash", "list"); stashes != "" {
		t.Fatalf("the stash did not pop: %q", stashes)
	}
	expectStory(t, folder)
}

// Leave holds: the delivery waits without another question until the files
// change, and then the Lead looks again.
func TestLeftDeliveryFilesWaitUntilTheyChange(t *testing.T) {
	t.Parallel()
	e, s, lead := refusedDelivery(t, func(byPath map[string]string) operatorChangesTurn {
		question := "Is the new ending yours to keep?"
		return operatorChangesTurn{Commit: []string{}, Ask: []string{byPath["Story.md"]}, CommitMessage: "Write the ending", Question: &question}
	})
	ctx := t.Context()
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	if err := e.execute(ctx, s); err != nil {
		t.Fatal(err)
	}
	answerCard(t, e, s, openCards(t, e, s)[0], "leave")
	if err := e.execute(ctx, s); err != nil || s.Done || s.Wait == nil || s.Wait.Kind != waitOperatorChanges || s.until().IsZero() || len(openCards(t, e, s)) != 0 || lead.turns != 1 {
		t.Fatalf("Leave did not wait: done=%v wait=%+v turns=%d err=%v", s.Done, s.Wait, lead.turns, err)
	}
	gittest.Write(t, folder, "Story.md", operatorStory+"ten\n")
	s.Wait.Payload.Until = s.until().AddDate(-1, 0, 0)
	for range 2 { // the first run wakes the project, the second delivers
		if err := e.execute(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if len(openCards(t, e, s)) != 1 || lead.turns != 2 {
		t.Fatalf("changed files were not looked at again: cards=%d turns=%d", len(openCards(t, e, s)), lead.turns)
	}
}

// A refusal that isn't about the operator's uncommitted files goes to the
// Lead as failing work, with Git's own words.
func TestRefusalNotAboutLocalChangesGoesToALeadRepair(t *testing.T) {
	t.Parallel()
	e, s, lead := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		t.Fatal("an ignored file is not the operator's uncommitted work")
		return operatorChangesTurn{}
	})
	ctx := t.Context()
	folder := s.Repository.Folder
	if err := os.MkdirAll(filepath.Join(folder, ".git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, folder, ".git/info/exclude", "/Guide.md\n")
	gittest.Write(t, folder, "Guide.md", "my ignored copy\n")
	if err := e.execute(ctx, s); err != nil {
		t.Fatal(err)
	}
	if s.Done || s.Delivery != nil || s.Repairs != 1 || len(lead.other) != 1 {
		t.Fatalf("not a Lead repair: done=%v delivery=%v repairs=%d turns=%d", s.Done, s.Delivery != nil, s.Repairs, len(lead.other))
	}
	if prompt := lead.other[0]; !strings.Contains(prompt, "The milestone's work failed") || !strings.Contains(prompt, "Guide.md") {
		t.Fatalf("the repair does not carry Git's refusal: %s", prompt)
	}
	cards := openCards(t, e, s)
	if len(cards) != 1 || cards[0].Card.QuestionCard.Question != "How should the milestone go on?" {
		t.Fatalf("want only the Lead's question: %+v", cards)
	}
	if body, _ := os.ReadFile(filepath.Join(folder, "Guide.md")); string(body) != "my ignored copy\n" {
		t.Fatalf("the ignored file changed: %q", body)
	}
}

// putAsideDuringRecheck is a refused delivery whose leftover, the
// operator's Story.md, is put aside while the operator commits other work,
// so the delivery is re-applied and checked again with Story.md in the
// stash. during runs in that check.
func putAsideDuringRecheck(t *testing.T, during func(folder string)) (*Engine, *projectState) {
	t.Helper()
	folder := ""
	e, s, lead := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	decide := lead.decide
	lead.decide = func(byPath map[string]string) operatorChangesTurn {
		if lead.turns == 1 {
			operatorCommit(t, folder, "Notes.md")
		}
		return decide(byPath)
	}
	folder = s.Repository.Folder
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(checks.Request) { during(folder) }}
	gittest.Write(t, folder, "Story.md", operatorStory)
	return e, s
}

// A Stop while the delivery is checked again doesn't lose the put-aside
// files: they come back from the stash at once, and the delivery's record of
// the stash is cleared.
func TestStopDuringRecheckBringsPutAsideFilesBack(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	e, s := putAsideDuringRecheck(t, func(string) { stop() })
	if err := e.execute(ctx, s); !errors.Is(err, context.Canceled) {
		t.Fatalf("the Stop did not interrupt the delivery: %v", err)
	}
	folder := s.Repository.Folder
	if stashes := gittest.Git(t, folder, "stash", "list"); stashes != "" {
		t.Fatalf("the put-aside files stayed in the stash: %q", stashes)
	}
	if body, _ := os.ReadFile(filepath.Join(folder, "Story.md")); string(body) != operatorStory {
		t.Fatalf("Story.md did not come back: %q", body)
	}
	if d := loadState(t, e, s.ChannelID).Delivery; d == nil || len(d.PutAside) != 0 {
		t.Fatalf("the delivery still records a stash: %+v", d)
	}
}

// After a crash between the stash and its pop, the next pass brings the
// saved stash back before it delivers.
func TestNextPassBringsBackFilesPutAsideBeforeACrash(t *testing.T) {
	t.Parallel()
	e, s, _ := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	gittest.Git(t, folder, "stash", "push", "--quiet", "--", "Story.md")
	s.Delivery.PutAside = []workspace.Stash{{Folder: folder, Commit: gittest.Git(t, folder, "rev-parse", "refs/stash")}}
	if err := e.execute(t.Context(), s); err != nil || !s.Done {
		t.Fatalf("not delivered: done=%v err=%v", s.Done, err)
	}
	if stashes := gittest.Git(t, folder, "stash", "list"); stashes != "" {
		t.Fatalf("the stash saved before the crash stayed: %q", stashes)
	}
	expectStory(t, folder)
}

// An editor writing a put-aside file again while the delivery is checked
// makes Git refuse once more. The Lead looks at the file again, the delivery
// lands around it, and no repair is used up.
func TestEditorRewritingAPutAsideFileIsJudgedAgain(t *testing.T) {
	t.Parallel()
	rewrites := 0
	e, s := putAsideDuringRecheck(t, func(folder string) {
		if rewrites++; rewrites == 1 {
			gittest.Write(t, folder, "Story.md", operatorStory)
		}
	})
	if err := e.execute(t.Context(), s); err != nil || !s.Done || s.Repairs != 0 {
		t.Fatalf("not delivered around the rewritten file: err=%v done=%v repairs=%d", err, s.Done, s.Repairs)
	}
}

// With a leftover put aside, Git may still refuse for another reason. That
// goes to the Lead too, and the leftover comes back.
func TestRefusalAfterPuttingFilesAsideGoesToALeadRepair(t *testing.T) {
	t.Parallel()
	e, s, lead := refusedDelivery(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Story.md", operatorStory)
	gittest.Write(t, folder, ".git/info/exclude", "/Guide.md\n")
	gittest.Write(t, folder, "Guide.md", "my ignored copy\n")
	if err := e.execute(t.Context(), s); err != nil || s.Done || s.Repairs != 1 {
		t.Fatalf("not a Lead repair: done=%v repairs=%d err=%v", s.Done, s.Repairs, err)
	}
	if len(lead.other) != 1 || !strings.Contains(lead.other[0], "Guide.md") {
		t.Fatalf("the repair does not carry Git's refusal: %q", lead.other)
	}
	if body, _ := os.ReadFile(filepath.Join(folder, "Story.md")); string(body) != operatorStory {
		t.Fatalf("Story.md did not come back: %q", body)
	}
}
