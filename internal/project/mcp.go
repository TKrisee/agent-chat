package project

import (
	"context"
	"errors"
	"sync"

	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

type mcpChannel struct {
	runner.Channel
	session       *mcpproxy.Session
	once          sync.Once
	sessionErr    error
	clearActivity func()
	reopen        func(context.Context) (runner.Channel, error)
}

func (ch *mcpChannel) Unwrap() runner.Channel { return ch.Channel }

func (ch *mcpChannel) Reopen(ctx context.Context) (runner.Channel, error) {
	if err := ch.closeMCP(); err != nil {
		return nil, err
	}
	return ch.reopen(ctx)
}

func (ch *mcpChannel) closeMCP() error {
	if ch.session == nil {
		return nil
	}
	ch.once.Do(func() { ch.sessionErr = ch.session.Close(); ch.clearActivity() })
	if ch.sessionErr != nil {
		return errors.New("could not settle the project MCP session")
	}
	return nil
}

func (ch *mcpChannel) Close(ctx context.Context) error {
	err := ch.closeMCP()
	return errors.Join(err, ch.Channel.Close(ctx))
}

func (e *Engine) mcpConfig(ctx context.Context, projectID, role string) (map[string]store.MCPRuntimeServer, string, error) {
	if projectID == "" || e.cfg.Store == nil {
		return nil, "", nil
	}
	records, generation, err := e.cfg.Store.MCPConfig(ctx, store.OperatorID, projectID, role)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		return nil, "", err
	}
	if err != nil {
		return nil, "", errors.New("could not load project MCP servers")
	}
	return records, generation, nil
}

func mcpRole(role string, writable bool, scope turnScope) string {
	if scope.StatusOnly || scope.OfflineOnly || scope.mcpDirectory == "" || scope.ProjectID == "" {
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
	records := scope.mcpRecords
	if records == nil {
		var err error
		records, _, err = e.mcpConfig(ctx, scope.ProjectID, role)
		if err != nil {
			return nil, err
		}
	}
	reopen := func(next context.Context) (runner.Channel, error) {
		fresh := scope
		fresh.mcpRecords = nil
		return e.openMCP(next, opts, role, fresh)
	}
	appTools := scope.appTools
	if e.cfg.MCPProxy == nil || e.cfg.MCPProxyURL == "" {
		appTools = nil
	}
	if len(records) == 0 && len(appTools) == 0 {
		channel, err := e.cfg.Runner.Open(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &mcpChannel{Channel: channel, reopen: reopen}, nil
	}

	if e.cfg.MCPProxy == nil || e.cfg.MCPProxyURL == "" {
		return nil, errors.New("project MCP proxy is unavailable")
	}
	if scope.mcpRepository.Folder != "" && e.cfg.Workspaces != nil {
		if _, err := e.cfg.Workspaces.InternalTip(ctx, scope.mcpRepository); err != nil {
			return nil, errors.New("could not verify the project folder for MCP")
		}
	}
	upstreams := make(map[string]mcpproxy.Upstream, len(records))
	for name, record := range records {
		if len(opts.WarmReadRoots) > 0 && record.Command != "" {
			return nil, errors.New("use private warm copies with normal-access MCP command servers")
		}
		upstreams[name] = mcpproxy.Upstream{
			ID: record.ID, Command: record.Command, Args: record.Args, Env: record.Env, URL: record.URL, Headers: record.Headers,
		}
	}
	activity, clearActivity := e.mcpActivity(scope.mcpChannels)
	session, err := e.cfg.MCPProxy.Open(mcpproxy.Scope{
		ProjectID: scope.ProjectID, Role: role, CWD: scope.mcpDirectory, Servers: upstreams,
		Internal: appTools, Activity: activity,
	})
	if err != nil {
		clearActivity()
		return nil, errors.New("could not open the project MCP session")
	}
	openOpts := opts
	openOpts.MCPProxy = &runner.MCPProxy{URL: e.cfg.MCPProxyURL, Token: session.Token()}
	channel, err := e.cfg.Runner.Open(ctx, openOpts)
	if err != nil {
		_ = session.Close()
		clearActivity()
		return nil, err
	}
	return &mcpChannel{Channel: channel, session: session, clearActivity: clearActivity, reopen: reopen}, nil
}

func (e *Engine) mcpActivity(channels []string) (func(server, tool string, active bool), func()) {
	var mu sync.Mutex
	type toolKey struct{ server, tool string }
	activeCalls := map[toolKey][][]store.ActivityHandle{}
	closed := false
	activity := func(server, tool string, active bool) {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		key := toolKey{server, tool}
		if active {
			var handles []store.ActivityHandle
			for _, channel := range channels {
				if channel != "" {
					handles = append(handles, e.cfg.Store.BeginActivity(channel, "Using "+server+"'s "+tool+" tool"))
				}
			}
			activeCalls[key] = append(activeCalls[key], handles)
			return
		}
		calls := activeCalls[key]
		if len(calls) == 0 {
			return
		}
		for _, handle := range calls[0] {
			handle.Clear()
		}
		if len(calls) == 1 {
			delete(activeCalls, key)
		} else {
			activeCalls[key] = calls[1:]
		}
	}
	clearActivity := func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, calls := range activeCalls {
			for _, handles := range calls {
				for _, handle := range handles {
					handle.Clear()
				}
			}
		}
		clear(activeCalls)
	}
	return activity, clearActivity
}
