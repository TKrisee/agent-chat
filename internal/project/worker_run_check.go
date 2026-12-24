package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type workerRunCheckKey struct{}

type workerCheckTool struct {
	engine   *Engine
	part     partSpec
	tree     workspace.Worktree
	request  checks.Request
	commands mcpproxy.Background
	last     checks.Result // of a command; its TreeID is the commit it ran on
}

func (e *Engine) workerCheckTool(s *projectState, part partSpec, tree workspace.Worktree, settings store.ProjectWorkspace) (*workerCheckTool, error) {
	if err := validateCheck(part.Check); err != nil {
		return nil, err
	}
	req, err := e.checkRequest(s.ProjectID, tree, part.Check, settings)
	if err != nil {
		return nil, err
	}
	return &workerCheckTool{engine: e, part: part, tree: tree, request: req}, nil
}

func (c *workerCheckTool) tool() mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "run_check", Timeout: c.request.Timeout + 20*time.Second,
		Description: "Run the exact planned check once on your files as they are now, in your folder. What the check changes there is undone afterwards, except in folders Git ignores, so edit nothing until you have its result. Takes no arguments. Call after your last edit. Do not run that check separately in a shell.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handle: func(ctx context.Context, _ json.RawMessage) (string, error) {
			return c.commands.Run(ctx, "run_check", true, messageCame+"Then call run_check again for the result. Change no file before that: the folder is put back to how it was when the check began, so your change would be lost.", c.run)
		},
	}
}

// messageCame is what a call returns when a message for the agent ends it early.
const messageCame = "It still runs and goes on by itself. A message came for you: read it, and answer it now if it needs an answer you haven't given. "

func (c *workerCheckTool) run(ctx context.Context) (string, error) {
	defer step(ctx, " is trying out the finished work")()
	err := c.engine.cfg.Workspaces.Check(ctx, c.tree, c.part.subject(), func(commit string) error {
		if c.last.Passed && c.last.TreeID == commit {
			return nil // nothing changed since it passed
		}
		result, err := c.engine.runCheck(ctx, commit, c.request)
		if err == nil {
			c.last = result
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return workerCheckOutput(c.last), nil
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

func workerCheckOutput(result checks.Result) string {
	status := "Check did not complete successfully."
	if result.Passed {
		status = "Check passed."
	}
	if result.ExitCode != nil {
		status += fmt.Sprintf(" Exit status %d.", *result.ExitCode)
	}
	if result.OutputLimited {
		status += " Showing the end of the output."
	}
	return strings.TrimSpace(status + "\n" + result.Stdout + "\n" + result.Stderr)
}
