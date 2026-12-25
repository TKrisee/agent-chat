package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// letOutside gives the Tester or the Reviewer the command tool in a project
// that allows commands outside the sandbox: Unity, for one, starts only there.
// It keeps its sandboxed shell for what has to keep running, except on
// Windows, where Claude's sandbox doesn't work. The returned context is for its
// turn.
func (e *Engine) letOutside(ctx context.Context, scope *turnScope, tree workspace.Worktree, settings store.ProjectWorkspace) (context.Context, error) {
	if !settings.ChecksOutsideSandbox {
		return ctx, nil
	}
	request, err := e.checkRequest(scope.ProjectID, tree, checkSpec{})
	if err != nil {
		return ctx, err
	}
	tool := &workerCheckTool{engine: e, project: scope.ProjectID, tree: tree, request: request}
	scope.Cache, scope.AllowOutsideWorkerCommands = request.Cache, runtime.GOOS == "windows"
	scope.appTools = append(scope.appTools, tool.hostCommandTool())
	return context.WithValue(ctx, workerRunCheckKey{}, tool), nil
}

// hostCommandTool is how an agent of either provider runs a command outside
// the sandbox, in a project that allows it.
func (c *workerCheckTool) hostCommandTool() mcpproxy.Internal {
	longest := int(checks.MaxWorkerCommand / time.Second)
	return mcpproxy.Internal{
		Name: "run_host_command", Timeout: checks.MaxWorkerCommand + longestWait + 20*time.Second,
		Description: fmt.Sprintf("Run a shell command in your working copy outside the sandbox, with network access. It can read the whole computer but write only in the working copy, $TMPDIR and cache folders; the system refuses every other write, also in the operator's home folder. Use $TMPDIR for temporary files: what is already in /tmp can't be removed. Leave nothing running: it ends with the command. One command at a time; leave command out to wait for one that still runs. %d seconds unless timeout_s says otherwise, at most %d. One with more than that may wait for its turn behind the others' long commands, so ask for no more than it needs. Never run git or gh: the app does that. Use run_check for the planned check.", longCommand/time.Second, longest),
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"doing"},
			"properties": map[string]any{
				"command":   map[string]any{"type": []string{"string", "null"}, "maxLength": 128 << 10},
				"doing":     text("What you do with the command, as a few plain words for the customer, who reads them while it runs: Playing the second level with two players."),
				"timeout_s": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": longest},
			},
		},
		Handle: c.runHostCommand,
	}
}

func (c *workerCheckTool) runHostCommand(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Command, Doing string
		Timeout        *int `json:"timeout_s"`
	}
	if json.Unmarshal(args, &in) != nil {
		return "", errors.New("command must be a shell command")
	}
	// Its sandboxed commands use the turn's folders too.
	req, place := c.request, workplaceOf(ctx)
	req.Command, req.Timeout, req.TurnHome, req.TurnTemp = in.Command, longCommand, place.home, place.temp
	if in.Timeout != nil {
		req.Timeout = min(time.Duration(*in.Timeout)*time.Second, checks.MaxWorkerCommand)
	}
	wait := strings.TrimSpace(in.Command) == ""
	start := func(ctx context.Context) (string, error) {
		defer c.engine.room(ctx, req.Timeout)()
		if err := c.engine.currentAccess(ctx, c.project, &req); err != nil {
			return "", err
		}
		if !req.ChecksOutsideSandbox {
			return "", &accessNeed{access: "outside_sandbox"}
		}
		doing := stepWords["command"]
		if in.Doing != "" {
			doing = ": " + hideSecrets(in.Doing)
		}
		defer step(ctx, doing)()
		return c.hostCommand(ctx, req)
	}
	if wait {
		start = nil
	}
	return c.commands.Run(ctx, "run_host_command", wait, messageCame+"Then call run_host_command without a command for the result.", start)
}

// took is what an agent goes by when it says how long something takes.
func took(began time.Time) string {
	return " It took " + time.Since(began).Round(time.Second).String() + "."
}

func (c *workerCheckTool) hostCommand(ctx context.Context, req checks.Request) (string, error) {
	began := time.Now()
	result, err := c.engine.cfg.Checks.RunWorkerCommand(ctx, req)
	// Before the agent's CLI looks at Git in the copy again.
	if err = errors.Join(err, c.engine.cfg.Workspaces.PointGit(c.tree)); err != nil {
		return "", fmt.Errorf("the command couldn't run normally: %w", err)
	}
	status := "Command ended."
	switch {
	case result.TimedOut:
		status = "Command timed out."
	case result.Cancelled:
		status = "Command cancelled."
	case result.ExitCode != nil:
		status = fmt.Sprintf("Exit status %d.", *result.ExitCode)
	}
	status += took(began)
	const shown = 16 << 10
	if result.OutputLimited || len(result.Stdout) > shown || len(result.Stderr) > shown {
		status += " Showing the end of the output."
	}
	return strings.TrimSpace(status + "\n" + tail(result.Stdout, shown) + "\n" + tail(result.Stderr, shown)), nil
}
