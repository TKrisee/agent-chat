package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// scriptedAgents answers each turn of a role with its next scripted answer,
// and records what the turn was given.
type scriptedAgents struct {
	t       *testing.T
	answers map[string][]any
	opens   []runner.SessionOptions
	inputs  []string
}

func (a *scriptedAgents) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	a.opens = append(a.opens, opts)
	return scriptedChannel(func(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
		a.inputs = append(a.inputs, turn.Input)
		next := a.answers[opts.Role]
		if len(next) == 0 {
			a.t.Fatalf("unexpected %s turn: %s", opts.Role, turn.Input)
		}
		a.answers[opts.Role] = next[1:]
		return jsonTurn(next[0])
	}), nil
}

func (*scriptedAgents) Close() error { return nil }

// shop is an app with an empty Shop, a projects folder of its own and agents
// that answer from a script.
func shop(t *testing.T) (*Engine, *scriptedAgents, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "shop.sqlite3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	projects := filepath.Join(root, "projects")
	if _, err := db.UpdateSettingsWithCatalog(t.Context(), store.SettingsPatch{ProjectsDir: &projects}, nil); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	agents := &scriptedAgents{t: t, answers: map[string][]any{}}
	return newEngine(Config{Store: db, Workspaces: ws, ContextDir: root, Runner: agents, Skills: noSkills(t)}), agents, root
}

func say(t *testing.T, e *Engine, channel, text string, attachments ...string) store.Message {
	t.Helper()
	message, err := e.cfg.Store.Send(t.Context(), store.SendInput{ClientID: "say: " + text, ChannelID: channel, Text: text, AttachmentIDs: attachments})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

// replyOnCard answers an open card with an option, or in the customer's words.
func replyOnCard(t *testing.T, e *Engine, card store.Message, text, option string) store.Message {
	t.Helper()
	message, err := e.cfg.Store.QueueAnswer(t.Context(), card.ID, "answer: "+card.ID+text+option, text, option)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func openCard(t *testing.T, e *Engine, channel string) store.Message {
	t.Helper()
	cards, err := e.cfg.Store.OpenQuestions(t.Context(), channel)
	if err != nil || len(cards) != 1 {
		t.Fatalf("wanted one open card: %d %v", len(cards), err)
	}
	return cards[0]
}

func noPending(t *testing.T, e *Engine) {
	t.Helper()
	if pending, err := e.cfg.Store.PendingProjectInputs(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("messages still wait: %+v %v", pending, err)
	}
}

// onlyState is the one project the app has saved, as a restart reads it.
func onlyState(t *testing.T, e *Engine) *projectState {
	t.Helper()
	states, err := e.load(t.Context())
	if err != nil || len(states) != 1 {
		t.Fatalf("wanted one project: %d %v", len(states), err)
	}
	for _, state := range states {
		return state
	}
	return nil
}

func newProject(name string, folders ...string) intake {
	return intake{Route: "new", Name: &name, Folders: folders}
}

// When the Shop can't tell which project is meant, it asks. The answer, in
// any words, is read together with the request, attachments included.
func TestShopAsksWhichProjectAndReadsTheAnswerWithTheRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, root := shop(t)
	db := e.cfg.Store
	project, channel, err := db.CreateProject(ctx, "", store.ProjectInput{Name: "My Sample Game", Folder: filepath.Join(root, "game")})
	if err != nil {
		t.Fatal(err)
	}
	repo := workspace.Project{Folder: project.Folder, CommonDir: filepath.Join(project.Folder, ".git")}
	states := map[string]*projectState{channel.ID: {ProjectID: project.ID, ChannelID: channel.ID, Repository: repo, Members: []memberState{mainMember(repo, "")}}}
	notes, err := db.SaveAttachment(ctx, store.ShopID, "scene-notes.txt", "text/plain", "file", []byte("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	forward := "Make the scene quieter."
	agents.answers["intake"] = []any{
		intake{Route: "ask", Question: &shopQuestion{Text: "Which one do you mean?", Options: []choice{{Label: "My Sample Game", Detail: "The game with the forest"}}}},
		intake{Route: "existing", ProjectID: &project.ID, ForwardText: &forward},
	}
	if err := e.intake(ctx, say(t, e, store.ShopID, "Make the scene quieter.", notes.ID), states); err != nil {
		t.Fatal(err)
	}
	noPending(t, e)
	card := openCard(t, e, store.ShopID)
	if !card.Card.FolderPicker || len(card.Card.Options) != 1 || card.Card.Options[0].Label != "My Sample Game" {
		t.Fatalf("the question doesn't offer the project and the folder picker: %+v", card.Card.QuestionCard)
	}
	if err := e.intake(ctx, replyOnCard(t, e, card, "the game one", ""), states); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Make the scene quieter.", notes.Name, "Which one do you mean?", "the game one", "My Sample Game"} {
		if !strings.Contains(agents.inputs[1], want) {
			t.Fatalf("the second look misses %q: %s", want, agents.inputs[1])
		}
	}
	messages, err := db.FilterMessages(ctx, channel.ID, "", false, 0, 10)
	if err != nil || len(messages) != 1 || messages[0].Text != forward || len(messages[0].Attachments) != 1 || messages[0].Attachments[0].Name != notes.Name {
		t.Fatalf("the project didn't get the request with its attachment: %+v %v", messages, err)
	}
	if cards, err := db.OpenQuestions(ctx, store.ShopID); err != nil || len(cards) != 0 {
		t.Fatalf("the answered question stayed open: %d %v", len(cards), err)
	}
}

// A plain question in the Shop gets a plain answer there, and no project.
func TestShopAnswersAPlainQuestion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, _ := shop(t)
	reply := "Lower the music volume and soften the footsteps."
	agents.answers["intake"] = []any{intake{Route: "answer", Reply: &reply}}
	if err := e.intake(ctx, say(t, e, store.ShopID, "What would a quieter scene need?"), nil); err != nil {
		t.Fatal(err)
	}
	view, err := e.cfg.Store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if messages := view.Messages[store.ShopID]; len(view.Projects) != 0 || len(messages) != 2 || messages[1].Text != reply {
		t.Fatalf("wanted the answer in the Shop and no project: %d projects, %+v", len(view.Projects), messages)
	}
	noPending(t, e)
}

// A new project gets a free folder without a question, and is saved waiting
// for its start card.
func TestNewProjectOpensInAFreeFolder(t *testing.T) {
	t.Parallel()
	e, agents, root := shop(t)
	for i, want := range []string{"grocery-list", "grocery-list-2"} {
		agents.answers["intake"] = []any{newProject("Grocery List")}
		if err := e.intake(t.Context(), say(t, e, store.ShopID, strings.Repeat("Build a grocery list. ", i+1)), nil); err != nil {
			t.Fatal(err)
		}
		states, err := e.load(t.Context())
		if err != nil || len(states) != i+1 {
			t.Fatalf("wanted %d projects: %d %v", i+1, len(states), err)
		}
		folder := filepath.Join(root, "projects", want)
		found := false
		for _, state := range states {
			found = found || state.Repository.Folder == folder && state.Starting && strings.Contains(state.Request, "Build a grocery list.")
		}
		if !found {
			t.Fatalf("no project waits for its start in %s: %+v", folder, states)
		}
	}
	noPending(t, e)
}

// The files of a project's first request are there for its agents to open.
func TestNewProjectKeepsTheFilesOfItsRequest(t *testing.T) {
	t.Parallel()
	e, agents, _ := shop(t)
	sketch, err := e.cfg.Store.SaveAttachment(t.Context(), store.ShopID, "sketch.txt", "text/plain", "text", []byte("two columns"))
	if err != nil {
		t.Fatal(err)
	}
	agents.answers["intake"] = []any{newProject("Grocery List")}
	if err := e.intake(t.Context(), say(t, e, store.ShopID, "Build it like this.", sketch.ID), nil); err != nil {
		t.Fatal(err)
	}
	_, path, _ := strings.Cut(onlyState(t, e).Request, "[attached: ")
	if data, err := os.ReadFile(strings.TrimSuffix(path, "]")); err != nil || string(data) != "two columns" {
		t.Fatalf("the Lead can't open %q: %v", path, err)
	}
}

// No agent guesses a folder: one the customer didn't write is refused, and
// the Shop asks. The folder they then choose is used, whatever part of the
// repository it names.
func TestShopWorksOnlyInFoldersTheCustomerNamed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, root := shop(t)
	game := filepath.Join(root, "game")
	gittest.Repo(t, game, gittest.Files{"art/sky.txt": "blue"})
	agents.answers["intake"] = []any{
		newProject("Quieter scene", game),
		intake{Route: "ask", Question: &shopQuestion{Text: "Which folder is the game in?"}},
		newProject("Quieter scene", filepath.Join(game, "art")),
	}
	if err := e.intake(ctx, say(t, e, store.ShopID, "Make the scene quieter in my game"), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(agents.inputs[1], "isn't written") {
		t.Fatalf("the guessed folder wasn't refused: %s", agents.inputs[1])
	}
	if err := e.intake(ctx, replyOnCard(t, e, openCard(t, e, store.ShopID), filepath.Join(game, "art"), "folder"), nil); err != nil {
		t.Fatal(err)
	}
	if state := onlyState(t, e); state.Repository.Folder != game || state.Repository.AppCreated || !state.Starting {
		t.Fatalf("the project isn't in the chosen repository: %+v", state.Repository)
	}
	noPending(t, e)
}

func TestARequestThatCannotBeSetUpSaysSo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, _ := shop(t)
	refusal := errors.New("the disk is full")
	e.cfg.AdmitWork = func(string) error { return refusal }
	agents.answers["intake"] = []any{newProject("Example")}
	request := say(t, e, store.ShopID, "Build an example.")
	if err := e.intake(ctx, request, nil); !errors.Is(err, refusal) {
		t.Fatalf("wanted the refusal: %v", err)
	}
	noPending(t, e)
	messages, err := e.cfg.Store.FilterMessages(ctx, store.ShopID, "", false, 0, 20)
	if err != nil || !slices.ContainsFunc(messages, func(m store.Message) bool {
		return m.Text == shopAttentionText && m.ReplyTo != nil && m.ReplyTo.MessageID == request.ID
	}) {
		t.Fatalf("the customer wasn't told: %+v %v", messages, err)
	}
}

func TestARepositoryNamedThroughAnotherPathIsTheSameProject(t *testing.T) {
	t.Parallel()
	repo := workspace.Project{Folder: "/tmp/primary", CommonDir: "/tmp/primary/.git"}
	existing := &projectState{ProjectID: "project", Repository: repo, Members: []memberState{mainMember(repo, "")}}
	states := map[string]*projectState{"channel": existing}
	linked := workspace.Project{Folder: "/tmp/other-checkout", CommonDir: "/tmp/primary/.git"}
	if got := sameRepository(states, linked); got != existing {
		t.Fatalf("another checkout of the repository: %+v", got)
	}
	other := workspace.Project{Folder: "/tmp/other", CommonDir: "/tmp/other/.git"}
	if got := sameRepository(states, other); got != nil {
		t.Fatalf("another repository: %+v", got)
	}
}
