package project

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
)

type mcpChannel struct {
	runner.Channel
	session *mcpproxy.Session
	turn    *atomic.Pointer[runningTurn]
	reopen  func(context.Context) (runner.Channel, error)
}

// runningTurn is a session's turn and the context it runs in.
type runningTurn struct {
	*runner.Turn
	ctx context.Context
}

// workplaceKey carries the workplace of the agent that calls an app tool.
type workplaceKey struct{}

// workplace is where an agent works: the folders its session may read, its
// own first, and the private home and TMPDIR of its running turn.
type workplace struct {
	folders    []string
	home, temp string
}

func workplaceOf(ctx context.Context) workplace {
	place, _ := ctx.Value(workplaceKey{}).(workplace)
	return place
}

func (ch *mcpChannel) Start(ctx context.Context, options runner.TurnOptions) (*runner.Turn, error) {
	turn, err := ch.Channel.Start(ctx, options)
	if err == nil && ch.turn != nil {
		ch.turn.Store(&runningTurn{turn, ctx})
	}
	return turn, err
}

func (ch *mcpChannel) Unwrap() runner.Channel { return ch.Channel }

func (ch *mcpChannel) Reopen(ctx context.Context) (runner.Channel, error) {
	if err := ch.closeMCP(); err != nil {
		return nil, err
	}
	return ch.reopen(ctx)
}

func (ch *mcpChannel) closeMCP() error {
	if ch.session != nil && ch.session.Close() != nil {
		return errors.New("could not settle the project MCP session")
	}
	return nil
}

func (ch *mcpChannel) Close(ctx context.Context) error {
	err := ch.closeMCP()
	return errors.Join(err, ch.Channel.Close(ctx))
}

func mcpRole(role string, writable bool, scope turnScope) string {
	if scope.mcpDirectory == "" || scope.ProjectID == "" {
		return ""
	}
	switch role {
	case "lead":
		return "lead"
	case "worker", "narrow":
		if writable && !scope.ReplyOnly {
			return "worker"
		}
	}
	return ""
}

func (e *Engine) openMCP(ctx context.Context, opts runner.SessionOptions, role string, scope turnScope) (runner.Channel, error) {
	records, _, err := e.cfg.Store.MCPRuntimeCatalog(ctx, scope.ProjectID, role)
	if err != nil {
		return nil, err
	}
	reopen := func(next context.Context) (runner.Channel, error) { return e.openMCP(next, opts, role, scope) }
	openOpts := opts
	openOpts.DeveloperInstructions += "\nUse only MCP tools made available through the Slop Machine project connection. Do not probe a separate native connector or guess a tool name. If a tool is absent, use available project evidence and state what you couldn't verify."
	if names := slices.Sorted(maps.Keys(records)); len(names) != 0 {
		openOpts.DeveloperInstructions += "\nThe project connection has these configured servers for this role: " + strings.Join(names, ", ") + ". These are server labels. Use the actual tools listed in the Slop Machine connection."
	}
	appTools := scope.appTools
	if e.cfg.MCPProxy == nil || e.cfg.MCPProxyURL == "" {
		appTools = nil
	}
	running, tools := new(atomic.Pointer[runningTurn]), slices.Clone(appTools)
	for i, tool := range appTools {
		openOpts.ToolTimeout = max(openOpts.ToolTimeout, tool.Timeout+5*time.Second)
		tools[i].Handle = func(ctx context.Context, args json.RawMessage) (string, error) {
			place := workplace{folders: slices.Concat([]string{opts.CWD}, opts.ReadRoots, opts.CompositeReadRoots)}
			if turn := running.Load(); turn != nil {
				place.home, place.temp = turn.Folders()
				for _, key := range []any{activityKey{}, seatKey{}} {
					ctx = context.WithValue(ctx, key, turn.ctx.Value(key))
				}
			}
			return tool.Handle(context.WithValue(ctx, workplaceKey{}, place), args)
		}
	}
	if len(records) == 0 && len(appTools) == 0 {
		channel, err := e.cfg.Runner.Open(ctx, openOpts)
		if err != nil {
			return nil, err
		}
		return &mcpChannel{Channel: channel, reopen: reopen}, nil
	}

	if e.cfg.MCPProxy == nil || e.cfg.MCPProxyURL == "" {
		return nil, errors.New("project MCP proxy is unavailable")
	}
	upstreams := make(map[string]mcpproxy.Upstream, len(records))
	for name, record := range records {
		upstream := mcpproxy.Upstream{
			ID: record.ID, Command: record.Command, Args: record.Args, URL: record.URL, RequireOAuth: record.OAuth,
		}
		if record.Protected {
			upstream.Resolve = func(ctx context.Context) (mcpproxy.Upstream, error) {
				resolved, err := e.cfg.Store.ResolveMCPRuntime(ctx, scope.ProjectID, role, record.ID, record.Revision)
				if err != nil {
					return mcpproxy.Upstream{}, err
				}
				return mcpproxy.Upstream{ID: resolved.ID, Command: resolved.Command, Args: resolved.Args, URL: resolved.URL,
					Env: resolved.Env, Headers: resolved.Headers, RequireOAuth: record.OAuth}, nil
			}
		}
		upstreams[name] = upstream
	}
	session, err := e.cfg.MCPProxy.Open(mcpproxy.Scope{
		CWD: scope.mcpDirectory, Servers: upstreams,
		Internal: tools, Activity: func(server string) func() {
			if turn := running.Load(); turn != nil {
				return step(turn.ctx, " is using "+server)
			}
			return func() {}
		},
	})
	if err != nil {
		return nil, errors.New("could not open the project MCP session")
	}
	openOpts.MCPProxy = &runner.MCPProxy{URL: e.cfg.MCPProxyURL, Token: session.Token()}
	channel, err := e.cfg.Runner.Open(ctx, openOpts)
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	return &mcpChannel{Channel: channel, session: session, turn: running, reopen: reopen}, nil
}
