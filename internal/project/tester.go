package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// The Tester tries an imported project out the way a customer would, while
// the Lead reads through it. Nothing waits for it. It tells the Lead in the
// chat what it found, so the start card has it, or a new card does when it
// comes later. When the project needs a program that isn't allowed yet, such as
// Unity, it tries again once the customer has allowed that for the work. A run
// is only in memory: until there is a card, a restart of the app starts a new
// one.

type testRun struct {
	projectID, channelID, request string
	folders                       []workspace.Checkout // the main folder first
	provider, model, effort       string
	allowed                       string // what the customer has allowed since the first run
	// Guarded by activeMu.
	notes []string
	files []store.WorkerAttachment // what the notes show
	needs string                   // what the project must allow before the Tester can use it
	ended bool
}

type testerReport struct {
	Summary string  `json:"summary"`
	Needs   *string `json:"needs"`
}

func testerKey(channelID string) string { return "tester:" + channelID }

func testerID(projectID string) string { return "tester:" + projectID }

// newTest is the run an imported project starts with, or the second one once
// the project allows what the first one lacked. It is nil when none is needed.
func (e *Engine) newTest(ctx context.Context, s *projectState) *testRun {
	if s.Repository.AppCreated || s.Control != "" || s.Done {
		return nil
	}
	e.activeMu.Lock()
	before := e.tests[s.ProjectID]
	first, again := before == nil && s.Starting && s.Plan.Revision == 0, before != nil && before.ended && before.needs != ""
	e.activeMu.Unlock()
	if again {
		settings, err := e.cfg.Store.ProjectWorkspace(ctx, s.ProjectID)
		again = err == nil && settings.ChecksOutsideSandbox
	}
	if !first && !again {
		return nil
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	run := &testRun{projectID: s.ProjectID, channelID: s.ChannelID, request: s.Request}
	if again {
		run.allowed = before.needs
	}
	for _, member := range s.Members {
		folder := workspace.Checkout{Project: member.Repository, Commit: member.start()}
		for _, child := range member.Repository.Submodules {
			folder.Submodules = append(folder.Submodules, child.Path)
		}
		run.folders = append(run.folders, folder)
	}
	if e.tests == nil {
		e.tests = map[string]*testRun{}
	}
	e.tests[s.ProjectID] = run
	return run
}

// testing reports whether a Tester works in folders of the project's.
func (e *Engine) testing(projectID string) bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	run := e.tests[projectID]
	return run != nil && !run.ended
}

// tryOut runs the Tester and says in the chat what came of it.
func (e *Engine) tryOut(ctx context.Context, run *testRun) error {
	if err := e.testerIs(ctx, run, "running"); err != nil {
		return err
	}
	activity, clear := e.activity(ctx, "Tester", "Tester is trying out the project", run.channelID)
	limited, cancel := context.WithTimeout(activity, tryLimit)
	text, err := e.test(limited, run)
	cancel()
	clear()
	e.activeMu.Lock()
	run.ended = true
	if ctx.Err() != nil {
		delete(e.tests, run.projectID) // stopped, so Resume starts a new one
	}
	notes, files, needs := run.notes, run.files, run.needs
	e.activeMu.Unlock()
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	defer e.testerIs(settle, run, "offline")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		slog.Warn("The Tester could not finish", "project", run.projectID, "error", err)
		text = "I couldn't try out your project here. The work goes on without it."
		if len(notes) != 0 {
			text = "I couldn't finish trying out your project, so there may be more to find."
		}
	}
	post := store.ChatPost{ProjectID: run.projectID, From: testerID(run.projectID), Text: text, Files: files}
	if len(notes) != 0 {
		post.To, post.Text = "Lead", text+"\n- "+strings.Join(notes, "\n- ")
	}
	if needs != "" { // for the Lead to plan with
		post.To, post.Detail = "Lead", "The project needs outside_sandbox: "+needs+"."
		post.Text += "\n\nIf you want me to try again, switch on “Run outside the sandbox” in this project's Settings."
	}
	_, _, err = e.say(ctx, post)
	return err
}

func (e *Engine) testerIs(ctx context.Context, run *testRun, state string) error {
	return e.cfg.Store.UpdateMember(ctx, store.Member{ID: testerID(run.projectID), ProjectID: run.projectID, Name: "Tester", Kind: "tester",
		Provider: run.provider, Model: run.model, Effort: run.effort, State: state, Doing: "trying out the project"})
}

// test is the Tester's one turn, in folders of its own that go with
// everything in them. Closing the channel ends what it started.
func (e *Engine) test(ctx context.Context, run *testRun) (string, error) {
	if err := e.admitWork(run.folders[0].Project.Folder); err != nil {
		return "", err
	}
	trees, err := e.cfg.Workspaces.PrepareFolders(ctx, run.folders)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := e.cfg.Workspaces.Drop(context.WithoutCancel(ctx), run.projectID, trees...); err != nil {
			slog.Warn("Slop Machine kept the Tester's copy of a project", "project", run.projectID, "error", err)
		}
	}()
	tree := trees[0]
	tree.Siblings = trees[1:]
	config, err := e.cfg.Store.ProjectWorkspace(ctx, run.projectID)
	if err != nil {
		return "", err
	}
	if err := e.cfg.Workspaces.PrepareWarmInputs(ctx, tree, config.WarmFolders); err != nil {
		return "", err
	}
	notes, err := e.contextDir(run.projectID) // where the request's files are
	if err != nil {
		return "", err
	}
	scope := turnScope{
		ProjectID: run.projectID, ReadRoots: []string{notes}, CompositeReadRoots: siblingRoots(tree), GitData: tree.GitData(), UseHomeFolder: config.UseHomeFolder,
		mcpDirectory: tree.Path, appTools: []mcpproxy.Internal{e.findingTool(run)},
	}
	if ctx, err = e.letOutside(ctx, &scope, tree, config); err != nil {
		return "", err
	}
	channel, err := e.openTrying(ctx, tree.Path, "tester", "", scope)
	if err != nil {
		return "", err
	}
	defer closeChannel(channel)
	run.provider, run.model, run.effort = actualChoice(channel, "")
	if err := e.testerIs(ctx, run, "running"); err != nil {
		return "", err
	}
	input := "Try out the project in " + tree.Path + "."
	if roots := siblingRoots(tree); len(roots) != 0 {
		input += " Its other folders, read-only: " + strings.Join(roots, ", ") + "."
	}
	input += "\nWhat the customer asked for is only for you to know what matters to them and which language they write. Others do that work:\n" + run.request
	if run.allowed != "" {
		input += "\n\nYou have tried it before, without " + run.allowed + ". The customer has allowed that now, so try what you couldn't."
	}
	var report testerReport
	err = e.ask(ctx, channel, nil, "Tester", input, &report)
	if err == nil && report.Needs != nil && !config.ChecksOutsideSandbox {
		e.activeMu.Lock()
		run.needs = strings.TrimSpace(*report.Needs)
		e.activeMu.Unlock()
	}
	return report.Summary, err
}

// openTrying opens the Tester or the Reviewer on a model of the project's cost
// profile. Whose work it tries is a model too, or "": a model of another
// provider comes first then, and that model itself last. A small model works
// only when no other of its provider can now.
func (e *Engine) openTrying(ctx context.Context, folder, role, whose string, scope turnScope) (runner.Channel, error) {
	policy, err := e.costFor(ctx, scope.ProjectID)
	if err != nil {
		return nil, err
	}
	if policy == nil {
		return e.open(ctx, folder, role, "", "", true, scope)
	}
	models := slices.DeleteFunc(costprofile.Neutral(scope.ProjectID, policy.Models), func(model string) bool { return slices.Contains(policy.Small, model) })
	models = append(models, policy.Small...)
	provider, _ := modelChoice(whose)
	closeness := func(model string) int {
		switch other, _ := modelChoice(model); {
		case model == whose:
			return 2
		case other == provider:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(models, func(a, b string) int { return closeness(a) - closeness(b) })
	err = errors.New("no model can work now")
	for _, model := range models {
		efforts := policy.Supported(model)
		if len(efforts) == 0 {
			continue
		}
		channel, openErr := e.open(ctx, folder, role, efforts[min(1, len(efforts)-1)], model, true, scope)
		if openErr == nil {
			return channel, nil
		}
		err = openErr
	}
	return nil, err
}

// findingTool takes the Tester's findings one by one, so a run that ends
// early has still told what it found.
func (e *Engine) findingTool(run *testRun) mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "note_finding", Description: "Note one thing that is broken or confusing, as soon as you have seen it. The customer reads it.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"finding"},
			"properties": map[string]any{
				"finding": map[string]any{"type": "string", "minLength": 1, "description": "One or two short sentences in plain words: what happens, and what it means for the people who use it."},
				"files":   filesArgument,
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Finding string
				Files   []string
			}
			if err := json.Unmarshal(args, &in); err != nil || strings.TrimSpace(in.Finding) == "" {
				return "", errors.New("give the finding in plain words")
			}
			e.activeMu.Lock()
			defer e.activeMu.Unlock()
			files, err := workplaceOf(ctx).read(in.Files, run.files...)
			if err != nil {
				return "", err
			}
			run.notes, run.files = append(run.notes, strings.TrimSpace(in.Finding)), files
			return "Noted.", nil
		},
	}
}
