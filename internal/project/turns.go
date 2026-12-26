package project

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
)

var errInvalidResult = errors.New("invalid structured model result")

func (e *Engine) open(ctx context.Context, cwd, role, effort, model string, writable bool, scope ...turnScope) (runner.Channel, error) {
	promptRole := map[string]string{"narrow": "worker", "conflict": "worker"}[role]
	if promptRole == "" {
		promptRole = role
	}
	if len(scope) > 0 && scope[0].AttachmentOnly {
		promptRole = "picture"
	}
	instructions := e.prompts[promptRole]
	provider, model := modelChoice(model)
	opts := runner.SessionOptions{
		CWD: cwd, Model: model, Effort: effort, Role: role, Provider: provider,
		DeveloperInstructions: instructions,
	}
	var selected turnScope
	if len(scope) > 0 {
		selected = scope[0]
		opts.CompositeReadRoots, opts.GitData = selected.CompositeReadRoots, selected.GitData
		opts.ProjectID, opts.ReadRoots, opts.AvoidProvider = selected.ProjectID, selected.ReadRoots, selected.AvoidProvider
	}
	opts.Image = selected.Image
	opts.AllowWeb = slices.Contains([]string{"lead", "worker", "narrow"}, role) && !selected.AttachmentOnly
	if opts.AllowWeb {
		opts.DeveloperInstructions += "\nWeb access: on."
	}
	skillRole, trying := role, role == "tester" || role == "reviewer"
	if role == "conflict" || trying {
		opts.Role = "worker"
		opts.DisableImages = true
	}
	if trying { // a worker's turn, without its web search
		role, opts.Exact = "worker", true
	}
	if writable && role != "worker" && role != "narrow" && role != "conflict" {
		return nil, errors.New("only worker channels can edit project worktrees")
	}
	if role == "narrow" {
		opts.Role, opts.Narrow = "worker", true
	}
	opts.ReplyOnly, opts.KeepSession = selected.ReplyOnly, selected.KeepSession
	opts.Narrow = opts.Narrow || selected.Narrow
	if opts.Narrow {
		opts.Effort = "low"
	}
	if !selected.AttachmentOnly {
		if err := e.addSkillContext(&opts, skillRole, selected); err != nil {
			return nil, err
		}
	}
	if writable {
		opts.WritableRoot, opts.Cache = cwd, selected.Cache
	}
	if normalWorkerAccess(role, writable, selected) {
		opts.AllowWorkerNetwork = true
		opts.UseHomeFolder = selected.UseHomeFolder
		opts.AllowOutsideWorkerCommands = selected.AllowOutsideWorkerCommands
	}
	if e.offers(selected, postTool) {
		opts.DeveloperInstructions += e.chatGuidance(ctx)
	}
	if e.offers(selected, "run_check") {
		opts.DeveloperInstructions += "\nThis part offers the run_check tool."
	}
	switch {
	case opts.AllowOutsideWorkerCommands:
		opts.DeveloperInstructions += "\nCommands outside the sandbox: allowed, only with the app's run_host_command tool. Any other shell you have stays in the sandbox. Network: on."
	case opts.AllowWorkerNetwork:
		opts.DeveloperInstructions += "\nNetwork: on."
	default:
		opts.DeveloperInstructions += "\nNetwork: off."
	}
	if mcp := mcpRole(role, writable, selected); mcp != "" {
		return e.openMCP(ctx, opts, mcp, selected)
	}
	return e.cfg.Runner.Open(ctx, opts)
}

// offers reports whether the session has the app's tool of that name.
func (e *Engine) offers(scope turnScope, name string) bool {
	return e.cfg.MCPProxy != nil && e.cfg.MCPProxyURL != "" &&
		slices.ContainsFunc(scope.appTools, func(tool mcpproxy.Internal) bool { return tool.Name == name })
}

func modelChoice(model string) (string, string) {
	provider, name, qualified := strings.Cut(model, ":")
	if qualified && provider != "" && name != "" {
		return provider, name
	}
	return "", model
}

func actualChoice(channel runner.Channel, fallback string) (provider, model, effort string) {
	if provider, model, effort = runner.ChannelChoice(channel); provider == "" {
		provider, model = modelChoice(fallback)
	}
	return provider, model, effort
}

func closeChannel(channel runner.Channel) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = channel.Close(ctx)
}

var errAllowance = errors.New("the milestone turn allowance is exhausted")

type modelOutcomeError struct {
	Outcome  string
	Detail   string
	Provider string
	cause    error
}

func (e *modelOutcomeError) Error() string {
	if e.Detail == "" {
		return "model turn ended with " + e.Outcome
	}
	return "model turn ended with " + e.Outcome + ": " + e.Detail
}

func (e *modelOutcomeError) Unwrap() error { return e.cause }

// tryLimit is how long the Reviewer and the Tester may try something out. The
// app asks for their answer lastCall earlier, so that what they found counts.
const tryLimit, lastCall = 30 * time.Minute, 10 * time.Minute

type tryKey struct{}

// tryFor limits the turns of someone who tries something out.
func tryFor(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(ctx, tryKey{}, time.Now().Add(limit)), limit)
}

// callTime does so for such a turn, until the returned function is called.
func callTime(ctx context.Context, turn steerer, commands *mcpproxy.Background) func() bool {
	end, limited := ctx.Value(tryKey{}).(time.Time)
	return time.AfterFunc(time.Until(end)-lastCall, func() {
		if limited {
			_ = (&liveTurn{seat: &seat{commands: commands}, turn: turn}).steer(ctx, "Your time is up. Start nothing new and answer now, with what you have seen so far. Don't wait for a command that still runs: it ends when you answer. Say also what you didn't get to.")
		}
	}).Stop
}

func (e *Engine) ask(ctx context.Context, channel runner.Channel, state *projectState, schema, input string, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runID := "run-" + rand.Text()
	if state != nil && !state.copied {
		select {
		case <-pausing(ctx):
			return errInputPending
		default:
		}
		state.mu.Lock()
		// The last turn of the allowance is kept for the Lead.
		limit := state.Allowance
		if schema != "LeadTurn" && schema != "OperatorChanges" {
			limit--
		}
		if !state.Done && state.Turns >= limit {
			state.mu.Unlock()
			return errAllowance
		}
		if !state.Done {
			state.Turns++
		}
		err := e.saveLocked(ctx, state)
		state.mu.Unlock()
		if err != nil {
			return err
		}
	}
	options := runner.TurnOptions{Input: input, Schema: e.schemas[schema]}
	at, seated := ctx.Value(seatKey{}).(*seat)
	var commands *mcpproxy.Background
	if seated {
		commands = at.commands
	}
	if checkTool, _ := ctx.Value(workerRunCheckKey{}).(*workerCheckTool); checkTool != nil {
		if err := e.cfg.Workspaces.PointGit(checkTool.tree); err != nil {
			return err
		}
		commands = &checkTool.commands
	}
	if commands != nil {
		defer commands.Open(ctx)()
	}
	turn, err := channel.Start(ctx, options)
	if err != nil {
		return &modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: err.Error(), cause: err}
	}
	defer callTime(ctx, turn, commands)()
	if seated {
		defer e.listen(at, turn)()
	}
	steps := map[string]func(){}
	defer func() {
		for _, done := range steps {
			done()
		}
	}()
	var final []byte
	cancelSignal := ctx.Done()
	var cancelDone <-chan struct{}
	for {
		select {
		case <-cancelSignal:
			cancelSignal = nil
			drain, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			cancelDone = drain.Done()
			go func() { _ = turn.Interrupt(drain) }()
		case <-cancelDone:
			return &modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: "cancellation had no confirmed terminal event", cause: ctx.Err()}
		case event, ok := <-turn.Events:
			if !ok {
				// A turn without a terminal event is a failed turn; the Lead
				// repairs the part like any other failure.
				return &modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: "model channel closed without a terminal event"}
			}
			switch event.Kind {
			case runner.EventActivity:
				showStep(ctx, steps, event)
			case runner.EventFinal:
				final = event.Data
			case runner.EventEnd:
				recordGeneratedImages(ctx, event.GeneratedImages)
				provider, _, _ := actualChoice(channel, "")
				outcome := &modelOutcomeError{Outcome: event.Outcome, Detail: event.Text, Provider: provider}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if event.Outcome != runner.OutcomeCompleted {
					if event.Outcome == runner.OutcomeFailed && event.Text == runner.ErrFinalSchema.Error() {
						return fmt.Errorf("%w: %s", errInvalidResult, event.Text)
					}
					return outcome
				}
				if len(final) == 0 {
					return errInvalidResult
				}
				// A retried turn decodes into the same value; a null must not
				// keep the rejected answer's field.
				reflect.ValueOf(out).Elem().SetZero()
				if err := json.Unmarshal(final, out); err != nil {
					return fmt.Errorf("%w: %v", errInvalidResult, err)
				}
				if report, ok := out.(*workerReport); ok {
					report.runID = runID
				}
				return nil
			}
		}
	}
}

func (e *Engine) askValid(ctx context.Context, channel runner.Channel, state *projectState, schema, prompt string, out any, validate func() error) error {
	err := e.ask(ctx, channel, state, schema, prompt, out)
	if err != nil && !errors.Is(err, errInvalidResult) {
		return err
	}
	if err == nil {
		err = validate()
	}
	if err != nil {
		if err := e.ask(ctx, channel, state, schema, correctionPrompt(schema, prompt, err), out); err != nil {
			return err
		}
		return validate()
	}
	return nil
}

func correctionPrompt(schema, original string, cause error) string {
	return "Return one complete corrected " + schema + " result using the same output schema. Keep valid decisions and fix every rejected field below.\n\n" +
		"Validation errors:\n" + cause.Error() + "\n\nOriginal request and constraints:\n" + original
}

// contextDir holds what the app writes down for a project's agents.
func (e *Engine) contextDir(projectID string) (string, error) {
	dir := filepath.Join(e.cfg.ContextDir, "project-"+safeID(projectID))
	return dir, os.MkdirAll(dir, 0o700)
}

func (e *Engine) contextPacket(ctx context.Context, state *projectState) (string, error) {
	tip, tipErr := e.cfg.Workspaces.InternalTip(ctx, state.Repository)
	dir, dirErr := e.contextDir(state.ProjectID)
	answers, answersErr := e.answers(ctx, state)
	times, timesErr := e.cfg.Store.WorkTimes(ctx, state.ProjectID)
	if err := errors.Join(tipErr, dirErr, answersErr, timesErr); err != nil {
		return "", err
	}
	type note struct{ ID, Text string }
	notes := make([]note, len(state.Assumptions))
	for i, text := range state.Assumptions {
		notes[i] = note{noteID(text), text}
	}
	data, err := json.MarshalIndent(struct {
		Request, Brief, Tip  string
		Requirements         []requirement
		Roadmap              []milestone
		Assumptions          []note // oldest first
		Plan                 plan
		Answers              []string
		Completed            map[string]partReceipt
		WorkersAtOnce        int          `json:"workers_at_once"`
		WarmFolderCandidates []string     `json:"warm_folder_candidates,omitempty"`
		Members              []memberView `json:"members,omitempty"`
	}{state.Request, state.Brief, tip, state.Requirements, state.Roadmap, notes, state.Plan, answers, state.Completed, cap(e.slots), e.cfg.Workspaces.WarmDirectoryCandidates(ctx, state.Repository), state.memberViews()}, "", "  ")
	if err != nil {
		return "", err
	}
	past, err := json.Marshal(times) // for the Lead's estimates only
	file := filepath.Join(dir, "context.json")
	return file, errors.Join(err, writeStateFile(filepath.Join(dir, "times.json"), past), writeStateFile(file, data))
}
