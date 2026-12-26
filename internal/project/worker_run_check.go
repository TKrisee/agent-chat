package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

type workerRunCheckKey struct{}

type workerCheckTool struct {
	engine   *Engine
	project  string
	part     partSpec
	tree     workspace.Worktree
	request  checks.Request
	commands mcpproxy.Background
	last     checks.Result // of a command; its TreeID is the commit it ran on
	packed   bool          // whether there were packed files after it, which Git doesn't see
	took     string        // how long it took
	untold   bool          // it ended after its call had returned early, so the worker hasn't read it yet
}

func (e *Engine) workerCheckTool(s *projectState, part partSpec, tree workspace.Worktree) (*workerCheckTool, error) {
	if err := validateCheck(part.Check); err != nil {
		return nil, err
	}
	req, err := e.checkRequest(s.ProjectID, tree, part.Check)
	if err != nil {
		return nil, err
	}
	return &workerCheckTool{engine: e, project: s.ProjectID, part: part, tree: tree, request: req}, nil
}

func (c *workerCheckTool) tool() mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "run_check", Timeout: c.request.Timeout + longestWait + 20*time.Second,
		Description: "Run the exact planned check once on your files as they are now, in your folder. What the check changes there is undone afterwards, except in folders Git ignores, so edit nothing until you have its result. Takes no arguments. Call after your last edit. Do not run that check separately in a shell.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handle: func(ctx context.Context, _ json.RawMessage) (string, error) {
			const early = messageCame + "Then call run_check again for the result. Change no file before that: the folder is put back to how it was when the check began, so your change would be lost."
			said, err := c.commands.Run(ctx, "run_check", true, early, c.run)
			if err == nil && said != early {
				c.untold = false
			}
			return said, err
		},
	}
}

// messageCame is what a call returns when a message for the agent ends it early.
const messageCame = "It still runs and goes on by itself. A message came for you: read it, and answer it now if it needs an answer you haven't given. "

func (c *workerCheckTool) run(ctx context.Context) (string, error) {
	err := c.engine.cfg.Workspaces.Check(ctx, c.tree, c.part.subject(), func(commit string) error {
		packed, err := c.engine.cfg.Workspaces.Finished(c.tree)
		if err != nil {
			return err
		}
		if c.last.TreeID == commit && (!c.last.Passed && c.untold || c.last.Passed && len(packed) == 0 && !c.packed) {
			return nil // the worker hasn't read that it failed, or nothing changed since it passed
		}
		defer c.engine.room(ctx, c.request.Timeout)()
		defer step(ctx, " is trying out the finished work")()
		began := time.Now()
		result, err := c.engine.runCheck(ctx, c.project, commit, c.request)
		if err == nil {
			c.last, c.took, c.untold = result, took(began), true
			packed, err = c.engine.cfg.Workspaces.Finished(c.tree)
			c.packed = len(packed) != 0
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return workerCheckOutput(c.last, c.request.Timeout, c.took), nil
}

// updateTool lets a worker build on what the others finished since it began.
func (c *workerCheckTool) updateTool(s *projectState) mcpproxy.Internal {
	const name = "get_finished_work"
	return mcpproxy.Internal{
		Name: name, Timeout: time.Minute,
		Description: "Bring what the other workers have finished since you began into your folder. Your own changes stay. The app combines all parts at the end anyway: call it only when your part builds on theirs, or when your check fails over something that isn't yours.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handle: func(ctx context.Context, _ json.RawMessage) (string, error) {
			return c.commands.Run(ctx, name, true, messageCame+"Then call "+name+" again for the result.", func(ctx context.Context) (string, error) {
				return c.update(ctx, s)
			})
		},
	}
}

func (c *workerCheckTool) update(ctx context.Context, s *projectState) (string, error) {
	tree, files, err := c.engine.cfg.Workspaces.Update(ctx, c.tree, c.part.subject())
	if conflict := (*workspace.ConflictError)(nil); errors.As(err, &conflict) {
		return "Your folder stays as it is: the others changed the same places as you in " + strings.Join(conflict.Paths, ", ") + ". Finish your part on what you have; the app has these resolved when it combines it.", nil
	}
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "Your folder already has everything the others have finished.", nil
	}
	c.tree = tree
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Attempts[c.part.ID].Path != tree.Path {
		return "", errors.New("the plan has no use for this folder any more")
	}
	s.Attempts[c.part.ID] = tree
	text := fmt.Sprintf("Your folder has it now, with your own changes on top. %d files differ from before", len(files))
	if len(files) > 40 {
		files, text = files[:40], text+", among them"
	}
	return text + ": " + strings.Join(files, ", "), c.engine.saveLocked(ctx, s)
}

// result returns the worker's own run_check result for the current files. Its
// TreeID is the commit that holds them.
func (c *workerCheckTool) result(ctx context.Context) (checks.Result, error) {
	commit, err := c.engine.cfg.Workspaces.Commit(ctx, c.tree, c.part.subject())
	if err != nil {
		return checks.Result{}, err
	}
	if c.last.TreeID != commit {
		return checks.Result{}, errors.New("no run_check result matches the finished files; resume the part to check the current files")
	}
	return c.last, nil
}

func workerCheckOutput(result checks.Result, limit time.Duration, took string) string {
	status := "Check did not complete successfully."
	switch {
	case result.Passed:
		status = "Check passed."
	case result.TimedOut:
		status = fmt.Sprintf("Check stopped at its time limit of %s: something in it hangs or takes too long.", limit)
	}
	if result.ExitCode != nil {
		status += fmt.Sprintf(" Exit status %d.", *result.ExitCode)
	}
	status += took
	if result.OutputLimited {
		status += " Showing the end of the output."
	}
	return strings.TrimSpace(status + "\n" + result.Stdout + "\n" + result.Stderr)
}
