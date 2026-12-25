package project

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/contract/schemas"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// changesLead is the Lead of withChangesLead: decide picks the operator's
// changes by path, turns counts its turns, other keeps the input of each turn
// that was not about the operator's changes.
type changesLead struct {
	decide func(byPath map[string]string) operatorChangesTurn
	turns  int
	other  []string
}

var listingPath = regexp.MustCompile(`listed with their diffs in (\S+operator-changes\.json)`)

// story is a committed file the milestone and the operator both edit, at
// opposite ends, so Git can bring their edits together.
const story = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n"

func operatorChangesFixture(t *testing.T, decide func(map[string]string) operatorChangesTurn) (*Engine, *projectState, *changesLead) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "store.sqlite3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	git, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{"Settings.asset": "quality: 1\n", "README.md": "game\n", "Story.md": story})
	gittest.Git(t, folder, "config", "user.name", "Operator")
	gittest.Git(t, folder, "config", "user.email", "operator@example.invalid")
	repo := attachRepo(t, git, folder)
	source, err := db.Send(ctx, store.SendInput{ClientID: "request", ChannelID: store.ShopID, Text: "Build the boss fight"})
	if err != nil {
		t.Fatal(err)
	}
	p, c, err := db.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Game", Folder: repo.Folder})
	if err != nil {
		t.Fatal(err)
	}
	plan, target := initialPlan()
	state := &projectState{ProjectID: p.ID, ChannelID: c.ID, Repository: repo,
		Plan: plan, Roadmap: []milestone{target}, Members: []memberState{mainMember(repo, repo.InitialTip)}, Allowance: 20}
	e := newEngine(Config{Skills: noSkills(t), Store: db, Workspaces: git, ContextDir: root})
	lead := withChangesLead(t, e, decide)
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	return e, state, lead
}

// withChangesLead gives the engine a Lead that answers OperatorChanges turns.
func withChangesLead(t *testing.T, e *Engine, decide func(map[string]string) operatorChangesTurn) *changesLead {
	t.Helper()
	schema, err := schemas.Files.ReadFile("OperatorChanges.json")
	if err != nil {
		t.Fatal(err)
	}
	lead := &changesLead{decide: decide}
	// The Lead answers the OperatorChanges turn from the real listing the
	// app wrote, choosing files by path the way the Lead reads them.
	channel := scriptedChannel(func(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
		lead.turns++
		changes := listedChanges(t, turn.Input)
		if changes == nil {
			// Any other Lead turn, such as a repair, is kept and answered
			// with one blocking question.
			lead.other = append(lead.other, turn.Input)
			return jsonTurn(leadTurn{Questions: []question{{Text: "How should the milestone go on?", Blocking: true}}})
		}
		return jsonTurn(lead.decide(changes))
	})
	e.cfg.Runner = scriptedRunner(func(context.Context, runner.SessionOptions) (runner.Channel, error) { return channel, nil })
	e.schemas = map[string][]byte{"OperatorChanges": schema}
	e.leads, e.leadMCP = map[string]runner.Channel{}, map[string]string{}
	return lead
}

// listedChanges reads the paths of the operator's changes a Lead turn lists,
// or nil when the turn lists none.
func listedChanges(t *testing.T, input string) map[string]string {
	match := listingPath.FindStringSubmatch(input)
	if match == nil {
		return nil
	}
	data, err := os.ReadFile(match[1])
	if err != nil {
		t.Fatal(err)
	}
	var listing struct{ Changes []workspace.OperatorChange }
	if err := json.Unmarshal(data, &listing); err != nil {
		t.Fatal(err)
	}
	byPath := map[string]string{}
	for _, change := range listing.Changes {
		byPath[change.Path] = change.Path
	}
	return byPath
}

// attachRepo attaches folder the way intake does.
func attachRepo(t *testing.T, git *workspace.Manager, folder string) workspace.Project {
	t.Helper()
	repo, err := git.Attach(t.Context(), folder, safeID(folder))
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// integrateFiles is one part's work writing files, some of them in
// submodules, combined onto repo's private integration tip; it returns the
// combined commit.
func integrateFiles(t *testing.T, git *workspace.Manager, repo workspace.Project, files gittest.Files, submodules ...string) string {
	t.Helper()
	ctx := t.Context()
	tip, err := git.InternalTip(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := git.PrepareWork(ctx, []workspace.Checkout{{Project: repo, Commit: tip, Submodules: submodules}})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		gittest.Write(t, tree.Path, name, body)
	}
	part, err := git.Commit(ctx, tree, "Part")
	if err != nil {
		t.Fatal(err)
	}
	combined, err := git.Combine(ctx, repo, tip, tip, part, "Part")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(git.Advance(ctx, repo, tip, combined.Commit), git.Finish(tree)); err != nil {
		t.Fatal(err)
	}
	return combined.Commit
}

func openCards(t *testing.T, e *Engine, s *projectState) []store.Message {
	t.Helper()
	cards, err := e.cfg.Store.OpenQuestions(t.Context(), s.ChannelID)
	if err != nil {
		t.Fatal(err)
	}
	return cards
}

func answerCard(t *testing.T, e *Engine, s *projectState, card store.Message, option string) {
	t.Helper()
	answer, err := e.cfg.Store.QueueAnswer(t.Context(), card.ID, "answer-"+option+"-"+card.ID, "", option)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.answerCard(t.Context(), s, answer); err != nil {
		t.Fatal(err)
	}
}

func TestLeadLeavesEditorChurnAlone(t *testing.T) {
	t.Parallel()
	e, s, lead := operatorChangesFixture(t, func(map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{}, Ask: []string{}}
	})
	gittest.Write(t, s.Repository.Folder, "Settings.asset", "quality: 2\n")
	before := gittest.Git(t, s.Repository.Folder, "status", "--porcelain")
	waiting, err := e.judgeOperatorChanges(t.Context(), s)
	if err != nil || waiting || lead.turns != 1 {
		t.Fatalf("waiting=%v turns=%d err=%v", waiting, lead.turns, err)
	}
	if len(e.leads) != 0 {
		t.Fatal("the question took the Lead's own session, which can't change its answer format")
	}
	if after := gittest.Git(t, s.Repository.Folder, "status", "--porcelain"); after != before || len(openCards(t, e, s)) != 0 {
		t.Fatalf("churn was touched or asked about: %q", after)
	}
}

func TestLeadSkipsTheTurnForACleanFolder(t *testing.T) {
	t.Parallel()
	e, s, lead := operatorChangesFixture(t, func(map[string]string) operatorChangesTurn {
		t.Fatal("a clean folder asked the Lead")
		return operatorChangesTurn{}
	})
	if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || waiting || lead.turns != 0 {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
}

func TestLeadCommitsRealWorkAndTheAgentsStartFromIt(t *testing.T) {
	t.Parallel()
	e, s, _ := operatorChangesFixture(t, func(byPath map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{byPath["Notes.md"]}, Ask: []string{}, CommitMessage: "Add the boss fight notes"}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Notes.md", "phase two spawns adds\n")
	gittest.Write(t, folder, "Settings.asset", "quality: 2\n")
	if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	if got := gittest.Git(t, folder, "log", "-1", "--format=%an|%s|%(trailers:key=Agent-Chat-Change,valueonly)"); got != "Operator|Add the boss fight notes|"+s.ProjectID+" milestone 1" {
		t.Fatalf("operator commit: %q", got)
	}
	if status := gittest.Git(t, folder, "status", "--porcelain"); status != " M Settings.asset" {
		t.Fatalf("churn was committed or lost: %q", status)
	}
	// A restart here, before the milestone's base is saved, finds the
	// commit by its trailer.
	s = loadState(t, e, s.ChannelID)
	for range 2 {
		if err := e.prepareMilestoneMode(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	tip, err := e.cfg.Workspaces.InternalTip(t.Context(), s.Repository)
	if err != nil {
		t.Fatal(err)
	}
	if body := gittest.Git(t, folder, "show", tip+":Notes.md"); body != "phase two spawns adds" {
		t.Fatalf("the agents' base lacks the notes: %q", body)
	}
	if parent := gittest.Git(t, folder, "rev-parse", tip+"^"); parent != s.Repository.InitialTip || s.Members[0].Anchor != tip {
		t.Fatalf("carried more than once or measured from the wrong base: parent %s anchor %s tip %s", parent, s.Members[0].Anchor, tip)
	}
}

func TestCommitReachesTheAgentsWhenTheirBaseHasOtherHistory(t *testing.T) {
	t.Parallel()
	e, s, _ := operatorChangesFixture(t, func(byPath map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{byPath["Notes.md"]}, Ask: []string{}, CommitMessage: "Add notes"}
	})
	ctx := t.Context()
	git := e.cfg.Workspaces
	// Milestone 1 was delivered as a squash the operator's branch doesn't
	// share; the agents' base is that commit.
	milestoneOne := integrateFiles(t, git, s.Repository, gittest.Files{"Boss.cs": "class Boss {}\n"})
	s.Members[0].Anchor = milestoneOne
	s.Plan.Milestone.Number = 2
	gittest.Write(t, s.Repository.Folder, "Notes.md", "plan\n")
	if waiting, err := e.judgeOperatorChanges(ctx, s); err != nil || waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	if err := e.prepareMilestoneMode(ctx, s); err != nil {
		t.Fatal(err)
	}
	tip, err := git.InternalTip(ctx, s.Repository)
	if err != nil {
		t.Fatal(err)
	}
	files := gittest.Git(t, s.Repository.Folder, "ls-tree", "--name-only", tip)
	if !strings.Contains(files, "Boss.cs") || !strings.Contains(files, "Notes.md") || gittest.Git(t, s.Repository.Folder, "rev-parse", tip+"^") != milestoneOne {
		t.Fatalf("the agents' base %s has %q", tip, files)
	}
}

func TestUnsureFilesAreAskedOnceAndLeaveHolds(t *testing.T) {
	t.Parallel()
	e, s, lead := operatorChangesFixture(t, func(byPath map[string]string) operatorChangesTurn {
		question := "Is Notes.md part of the game?"
		return operatorChangesTurn{Commit: []string{}, Ask: []string{byPath["Notes.md"]}, CommitMessage: "Add notes", Question: &question}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Notes.md", "maybe\n")
	for range 2 {
		if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || !waiting {
			t.Fatalf("waiting=%v err=%v", waiting, err)
		}
	}
	cards := openCards(t, e, s)
	if len(cards) != 1 {
		t.Fatalf("want one card, got %d", len(cards))
	}
	question := cards[0].Card.QuestionCard
	var ids []string
	for _, option := range question.Options {
		ids = append(ids, option.ID)
	}
	if !slices.Equal(ids, []string{"commit", "stash", "reset", "leave"}) || !strings.Contains(question.Options[2].Detail, "Deletes 1 new files that were never saved: Notes.md") {
		t.Fatalf("card: %+v", question)
	}
	answerCard(t, e, s, cards[0], "leave")
	if len(openCards(t, e, s)) != 0 || e.parked(t.Context(), s) {
		t.Fatalf("the project still waits: parked=%v", e.parked(t.Context(), s))
	}
	if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || waiting || len(openCards(t, e, s)) != 0 || lead.turns != 3 {
		t.Fatalf("leave did not hold: waiting=%v turns=%d err=%v", waiting, lead.turns, err)
	}
	if status := gittest.Git(t, folder, "status", "--porcelain"); status != "?? Notes.md" {
		t.Fatalf("left files changed: %q", status)
	}
}

func TestOperatorChoicesRunAtOnceAndNeverOnAnEditedFile(t *testing.T) {
	t.Parallel()
	e, s, _ := operatorChangesFixture(t, func(byPath map[string]string) operatorChangesTurn {
		question := "Should the agents use these?"
		var ask []string
		for _, path := range []string{"Notes.md", "Draft.md"} {
			if id, ok := byPath[path]; ok {
				ask = append(ask, id)
			}
		}
		return operatorChangesTurn{Commit: []string{}, Ask: ask, CommitMessage: "Add design notes", Question: &question}
	})
	folder := s.Repository.Folder
	gittest.Write(t, folder, "Notes.md", "plan\n")
	if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || !waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	answerCard(t, e, s, openCards(t, e, s)[0], "commit")
	if got := gittest.Git(t, folder, "log", "-1", "--format=%s|%(trailers:key=Agent-Chat-Change,valueonly)"); got != "Add design notes|"+s.ProjectID+" milestone 1" {
		t.Fatalf("the Commit choice made %q", got)
	}
	gittest.Write(t, folder, "Draft.md", "first\n")
	if waiting, err := e.judgeOperatorChanges(t.Context(), s); err != nil || !waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	gittest.Write(t, folder, "Draft.md", "edited after asking\n")
	answerCard(t, e, s, openCards(t, e, s)[0], "reset")
	if body, err := os.ReadFile(filepath.Join(folder, "Draft.md")); err != nil || string(body) != "edited after asking\n" {
		t.Fatalf("an edited file was thrown away: %q %v", body, err)
	}
}

// With pushing on, a milestone starts from the remote's version. The file the
// Lead commits for it travels along: the worker has it, and it is pushed with
// the work. The operator's other local commits stay on their computer.
func TestWithPushingOnOnlyTheChosenCommitTravels(t *testing.T) {
	t.Parallel()
	var bare string
	p := newAnyRemoteProject(t, true, func(root string) string {
		sshRemote(t, root, filepath.Join(root, "project"), "team/app.git")
		bare = filepath.Join(root, "team/app.git")
		return "ssh://git@host.example/team/app.git"
	})
	gittest.Commit(t, p.folder, gittest.Files{"Private.md": "not for the agents\n"})
	gittest.Write(t, p.folder, "Notes.md", "plan\n")
	p.state.Plan.Parts[0].Check.Command = `test "$(cat Notes.md m1.txt)" = "$(printf 'plan\ndone')"`
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		channel, err := p.fake.Open(ctx, opts)
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			if changes := listedChanges(t, turn.Input); changes != nil {
				return jsonTurn(operatorChangesTurn{Commit: []string{changes["Notes.md"]}, Ask: []string{}, CommitMessage: "Add notes"})
			}
			return channel.Start(ctx, turn)
		}), err
	})}}
	p.run(t)
	if files := gittest.Git(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/milestone/m1"); files != "Notes.md\nREADME.md\nm1.txt" {
		t.Fatalf("the pushed branch holds %q", files)
	}
}

// A commit made for the operator that Git can't apply where the agents start
// is the Lead's to carry, with Git's message, like failed work: no Try again
// card, and the agents start without it.
func TestACommitThatDoesNotFitGoesToTheLead(t *testing.T) {
	t.Parallel()
	e, s, _ := operatorChangesFixture(t, func(byPath map[string]string) operatorChangesTurn {
		return operatorChangesTurn{Commit: []string{byPath["Notes.md"]}, Ask: []string{}, CommitMessage: "Add my notes"}
	})
	ctx := t.Context()
	git := e.cfg.Workspaces
	milestoneOne := integrateFiles(t, git, s.Repository, gittest.Files{"Notes.md": "the agents' notes\n"})
	s.Members[0].Anchor = milestoneOne
	s.Plan.Milestone.Number = 2
	gittest.Write(t, s.Repository.Folder, "Notes.md", "my notes\n")
	if waiting, err := e.judgeOperatorChanges(ctx, s); err != nil || waiting {
		t.Fatalf("waiting=%v err=%v", waiting, err)
	}
	err := e.prepareMilestoneMode(ctx, s)
	var failure *workFailure
	if !errors.As(err, &failure) || !strings.Contains(err.Error(), "Notes.md") || s.BranchMode == nil {
		t.Fatalf("want a work failure naming Notes.md and a started milestone, got %v", err)
	}
	if cards := openCards(t, e, s); len(cards) != 0 {
		t.Fatalf("a misfit commit asked the operator: %+v", cards)
	}
	if err := e.prepareMilestoneMode(ctx, s); err != nil {
		t.Fatalf("the milestone did not go on after the Lead's turn: %v", err)
	}
	if tip, err := git.InternalTip(ctx, s.Repository); err != nil || tip != milestoneOne {
		t.Fatalf("the agents start at %s, want %s: %v", tip, milestoneOne, err)
	}
}
