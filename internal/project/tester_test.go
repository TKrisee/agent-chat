package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
	"github.com/TKrisee/slop-machine/prompts"
)

// importedProject is a project that was just imported and waits for its start
// card. Its Tester runs try, and its Lead's turns get what lead returns.
func importedProject(t *testing.T, try func(context.Context, runner.SessionOptions) (testerReport, error), lead func(ctx context.Context, input string) leadTurn) (*Engine, *projectState) {
	t.Helper()
	e, s, _ := checkedDelivery(t)
	folder := filepath.Join(t.TempDir(), "shop")
	gittest.Repo(t, folder, gittest.Files{"index.html": "<h1>Shop</h1>\n"})
	repo := attachRepo(t, e.cfg.Workspaces, folder)
	s.Repository, s.Members, s.Request = repo, []memberState{mainMember(repo, repo.InitialTip)}, "Mach den Shop fertig"
	s.Starting, s.Plan, s.Roadmap, s.Delivery = true, plan{}, nil, nil
	s.Completed, s.Attempts = map[string]partReceipt{}, map[string]workspace.Worktree{}
	if err := e.save(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	prompt, err := prompts.Files.ReadFile("tester.md")
	if err != nil {
		t.Fatal(err)
	}
	e.prompts["tester"] = string(prompt)
	e.cfg.MCPProxy = mcpproxy.New(mcpproxy.Config{})
	server := httptest.NewServer(e.cfg.MCPProxy)
	t.Cleanup(func() { _ = e.cfg.MCPProxy.Close(); server.Close() })
	e.cfg.MCPProxyURL = server.URL
	e.cfg.Runner = scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			if !strings.HasPrefix(opts.DeveloperInstructions, "# Tester turn") {
				return jsonTurn(lead(ctx, turn.Input))
			}
			if !strings.Contains(turn.Input, "Mach den Shop fertig") {
				t.Error("the Tester doesn't know what the customer asked for")
			}
			report, err := try(ctx, opts)
			if err != nil {
				return nil, err
			}
			return jsonTurn(report)
		}), nil
	})
	return e, s
}

// shopCard is the Lead's card for that project, with what it knows from the
// Tester on it.
func shopCard(_ context.Context, input string) leadTurn {
	there := "A shop without a basket."
	if strings.Contains(input, "The menu can't be opened on a phone.") {
		there = "A shop whose menu can't be opened on a phone."
	}
	turn := startTurn("Finish the shop.")
	turn.Start.Existing = &there
	return turn
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// useTool calls one of the app's tools the way an agent's CLI does.
func useTool(ctx context.Context, opts runner.SessionOptions, name string, args map[string]any) (string, error) {
	client, err := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: opts.MCPProxy.URL, HTTPClient: &http.Client{Transport: bearer(opts.MCPProxy.Token)}}, nil)
	if err != nil {
		return "", err
	}
	defer client.Close()
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	said, _ := result.Content[0].(*mcp.TextContent)
	if result.IsError {
		return "", fmt.Errorf("%s was refused: %v", name, said)
	}
	return said.Text, nil
}

func noteFinding(ctx context.Context, opts runner.SessionOptions, finding string, files ...string) error {
	_, err := useTool(ctx, opts, "note_finding", map[string]any{"finding": finding, "files": files})
	return err
}

// leavesSandbox reports whether the turn has the app's tool for commands
// outside the sandbox.
func leavesSandbox(turn context.Context) bool {
	tool, _ := turn.Value(workerRunCheckKey{}).(*workerCheckTool)
	return tool != nil
}

func testerMessages(t *testing.T, e *Engine, s *projectState) []store.Message {
	t.Helper()
	messages, err := e.cfg.Store.FilterMessages(t.Context(), s.ChannelID, "", false, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(messages, func(message store.Message) bool { return message.Author.Name != "Tester" })
}

// cardSays waits for an open start card that says what is there.
func cardSays(t *testing.T, e *Engine, s *projectState, there string) {
	t.Helper()
	waitFor(t, "the card: "+there, func() bool {
		cards, err := e.cfg.Store.OpenQuestions(t.Context(), s.ChannelID)
		return err == nil && len(cards) == 1 && cards[0].Card.Start != nil && cards[0].Card.Start.Existing == there
	})
}

// next is what a fixture sends next; a missing one fails the test.
func next[T any](t *testing.T, sent <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-sent:
	case <-time.After(patience):
		t.Fatal("the fixture sent nothing")
	}
	return value
}

func gone(path string) bool { _, err := os.Lstat(path); return errors.Is(err, os.ErrNotExist) }

// The Lead doesn't wait for the Tester. What it finds goes to the Lead in the
// chat, and on the card.
func TestWhatTheTesterFindsGetsOnTheCard(t *testing.T) {
	t.Parallel()
	opened, carded := make(chan runner.SessionOptions, 1), make(chan struct{})
	e, s := importedProject(t, func(ctx context.Context, opts runner.SessionOptions) (testerReport, error) {
		if err := os.WriteFile(filepath.Join(opts.CWD, "index.html"), []byte("changed by a try"), 0o600); err != nil {
			return testerReport{}, err
		}
		opened <- opts
		<-carded
		if noteFinding(ctx, opts, "It shows elsewhere.", filepath.Join(filepath.Dir(opts.CWD), "other.png")) == nil {
			return testerReport{}, errors.New("a file from outside the folder was attached")
		}
		if err := os.WriteFile(filepath.Join(opts.CWD, "phone.png"), imageFixturePNG(t), 0o600); err != nil {
			return testerReport{}, err
		}
		return testerReport{Summary: "I tried the shop up to the payment."}, noteFinding(ctx, opts, "The menu can't be opened on a phone.", "phone.png")
	}, shopCard)
	runEngine(t, e)
	opts := next(t, opened)
	if opts.CWD == s.Repository.Folder || opts.WritableRoot != opts.CWD || !opts.AllowWorkerNetwork || len(opts.GitData) == 0 {
		t.Fatalf("the Tester doesn't have a worker's own folder and sandbox: %+v", opts)
	}
	if opts.AllowWeb {
		t.Fatal("the Tester got more than it needs")
	}
	cardSays(t, e, s, "A shop without a basket.")
	close(carded)
	cardSays(t, e, s, "A shop whose menu can't be opened on a phone.")
	if said := testerMessages(t, e, s); len(said) != 1 || said[0].TargetMemberID != leadID(s.ProjectID) || !strings.Contains(said[0].Text, "up to the payment") ||
		len(said[0].Attachments) != 1 || said[0].Attachments[0].Kind != "image" {
		t.Fatalf("want one message to the Lead with the picture: %+v", said)
	}
	if !gone(opts.CWD) {
		t.Fatal("the Tester's folder stayed")
	}
	if body, err := os.ReadFile(filepath.Join(s.Repository.Folder, "index.html")); err != nil || string(body) != "<h1>Shop</h1>\n" {
		t.Fatalf("the customer's project changed: %q %v", body, err)
	}
}

// A Tester that needed a program the sandbox refuses tells the Lead, and
// tries again with it once the customer has allowed that, also when the
// project's card is there by then.
func TestTheTesterTriesAgainOnceItsProgramIsAllowed(t *testing.T) {
	t.Parallel()
	opened := make(chan bool, 3)
	e, s := importedProject(t, func(ctx context.Context, _ runner.SessionOptions) (testerReport, error) {
		opened <- leavesSandbox(ctx)
		if leavesSandbox(ctx) {
			return testerReport{Summary: "I played the first level."}, nil
		}
		editor := "the game editor"
		return testerReport{Summary: "I couldn't start the game.", Needs: &editor}, nil
	}, shopCard)
	ctx := runEngine(t, e)
	if next(t, opened) {
		t.Fatal("the Tester left the sandbox before the customer allowed it")
	}
	cardSays(t, e, s, "A shop without a basket.")
	waitFor(t, "the Tester's word to the Lead", func() bool {
		said := testerMessages(t, e, s)
		return len(said) == 1 && said[0].TargetMemberID == leadID(s.ProjectID) && strings.Contains(said[0].Detail, "the game editor")
	})
	allowed := true
	if _, err := e.cfg.Store.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, nil, &allowed, nil); err != nil {
		t.Fatal(err)
	}
	if !next(t, opened) {
		t.Fatal("the second try can't start the program either")
	}
	waitFor(t, "what the second try found", func() bool { return len(testerMessages(t, e, s)) == 2 })
	waitFor(t, "the Lead to read it", func() bool {
		waiting, err := e.cfg.Store.PendingProjectInputs(ctx)
		return err == nil && len(waiting) == 0
	})
	if len(opened) != 0 {
		t.Fatal("the Tester tried a third time")
	}
}

func TestTesterThatFailsSaysSoOnceAndTheCardStays(t *testing.T) {
	t.Parallel()
	carded := make(chan struct{})
	e, s := importedProject(t, func(context.Context, runner.SessionOptions) (testerReport, error) {
		<-carded
		return testerReport{}, errors.New("fixture provider failed")
	}, shopCard)
	runEngine(t, e)
	cardSays(t, e, s, "A shop without a basket.")
	card := openCard(t, e, s.ChannelID)
	close(carded)
	waitFor(t, "the Tester's message", func() bool { return len(testerMessages(t, e, s)) != 0 })
	if said := testerMessages(t, e, s); len(said) != 1 || said[0].TargetMemberID != "" || strings.Contains(said[0].Text, "fixture provider") {
		t.Fatalf("want one plain message to the customer: %+v", said)
	}
	if now := loadState(t, e, s.ChannelID); now.Wait != nil || openCard(t, e, s.ChannelID).ID != card.ID {
		t.Fatal("the failed try changed the project")
	}
}

func TestStopAndRemoveEndTheTester(t *testing.T) {
	t.Parallel()
	trying := make(chan string, 2)
	e, s := importedProject(t, func(ctx context.Context, opts runner.SessionOptions) (testerReport, error) {
		trying <- opts.CWD
		<-ctx.Done()
		return testerReport{}, ctx.Err()
	}, func(ctx context.Context, input string) leadTurn {
		<-ctx.Done() // the card isn't there yet, so Resume tries the project again
		return shopCard(ctx, input)
	})
	ctx := runEngine(t, e)
	folder := next(t, trying)
	command := func(kind string) {
		t.Helper()
		message, err := e.cfg.Store.QueueControl(ctx, s.ProjectID, kind, kind)
		if err == nil {
			err = e.Submit(ctx, message)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	command("stop")
	waitFor(t, "Stop to end the Tester", func() bool { return gone(folder) })
	command("resume")
	folder = next(t, trying)
	if err := e.RemoveProject(ctx, s.ProjectID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Remove to end the Tester", func() bool { return !projectKept(t, e.cfg.Store, s.ProjectID) })
	if !gone(folder) {
		t.Fatal("the Tester outlived its project")
	}
	if worktrees := gittest.Git(t, s.Repository.Folder, "worktree", "list", "--porcelain"); strings.Count(worktrees, "worktree ") != 1 {
		t.Fatalf("Git still lists the app's folders:\n%s", worktrees)
	}
}

func TestOnlyAnImportedProjectWithoutACardIsTried(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*projectState){
		"new project":  func(s *projectState) { s.Repository.AppCreated = true },
		"started":      func(s *projectState) { s.Starting = false },
		"card written": func(s *projectState) { s.Plan.Revision = 1 },
		"stopped":      func(s *projectState) { s.Control = "stop" },
	} {
		s := &projectState{ProjectID: "p", Starting: true}
		change(s)
		if (&Engine{}).newTest(t.Context(), s) != nil {
			t.Errorf("%s: a Tester starts", name)
		}
	}
}

// The Reviewer's model is one of another provider than the worker's when it can
// work now, then another one of the same, then the same. The Tester, like it,
// takes any that can.
func TestTryingTakesTheModelFurthestFromTheWorkersThatCanWork(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	e.cfg.CostPolicy = func(context.Context, string) (costprofile.Policy, error) {
		return costprofile.New("all_in", "", store.CostProfile{}, []store.ProviderStatus{
			{Provider: "codex", Models: []store.ProviderModel{{ID: "gpt-main", IsDefault: true, Efforts: []string{"low", "medium", "high"}}, {ID: "gpt-luna", Efforts: []string{"low"}}}},
			{Provider: "claude", Models: []store.ProviderModel{{ID: "sonnet", IsDefault: true, Efforts: []string{"low", "medium"}}, {ID: "opus", Efforts: []string{"low", "medium"}}}},
		}), nil
	}
	for whose, want := range map[string][]string{
		"":              {"claude:opus medium", "claude:sonnet medium", "codex:gpt-main medium", "codex:gpt-luna low"},
		"claude:sonnet": {"codex:gpt-main medium", "codex:gpt-luna low", "claude:opus medium", "claude:sonnet medium"},
	} {
		var asked []string
		e.cfg.Runner = scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
			asked = append(asked, opts.Provider+":"+opts.Model+" "+opts.Effort)
			if len(asked) < len(want) {
				return nil, &runner.LimitError{Provider: opts.Provider, Reason: "reached its usage limit"}
			}
			return scriptedChannel(nil), nil
		})
		if _, err := e.openTrying(t.Context(), s.Repository.Folder, "tester", whose, turnScope{ProjectID: s.ProjectID}); err != nil {
			t.Fatal(err)
		}
		if whose == "" {
			slices.Sort(asked[:3]) // the big models favour no provider
		}
		if !slices.Equal(asked, want) {
			t.Errorf("trying the work of %q asked %q, want %q", whose, asked, want)
		}
	}
}
