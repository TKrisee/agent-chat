// Package mcpproxy is every agent's one MCP server. It forwards tools/list
// and tools/call to the servers configured in Settings and serves the app's
// own tools. The MCP SDK handles the protocol, transports, DNS-rebinding
// protection and the stdio process lifecycle.
package mcpproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Config struct {
	// HTTPClient supplies OAuth for one configured upstream, or nil for none.
	HTTPClient func(context.Context, string, Upstream) (*http.Client, error)
}

type Upstream struct {
	ID, Command, URL string
	Args             []string
	Env, Headers     map[string]string
	RequireOAuth     bool
	// Resolve fetches stored credentials when the upstream first connects.
	Resolve func(context.Context) (Upstream, error)
}

type Scope struct {
	CWD     string
	Servers map[string]Upstream
	// Internal tools are served by the app itself under their bare name, next
	// to the namespaced upstream tools.
	Internal []Internal
	// Activity shows a call to a server until the function it returns is called.
	Activity func(server string) (done func())
}

// Internal is an app-served tool. Handle returns the text the agent sees; an
// error is returned to the agent as a tool error, not a protocol failure.
type Internal struct {
	Name, Description string
	InputSchema       map[string]any
	Timeout           time.Duration
	Handle            func(ctx context.Context, arguments json.RawMessage) (string, error)
}

type Proxy struct {
	cfg      Config
	mu       sync.Mutex
	sessions map[string]*Session
}

type Session struct {
	proxy      *Proxy
	token      string
	scope      Scope
	ctx        context.Context
	cancel     context.CancelFunc
	downstream *mcp.Server
	handler    http.Handler
	upstreams  map[string]*upstream
	refreshMu  sync.Mutex
	tools      map[string]bool
	closeOnce  sync.Once
	closeErr   error
}

type upstream struct {
	mu     sync.Mutex
	spec   Upstream
	client *mcp.ClientSession
	// readOnly limits GitHub's MCP server to its read-only tools.
	readOnly bool
	// secrets are the values from the credential store that agents never see:
	// resolved header and env values and the OAuth tokens sent. They
	// have their own lock because OAuth requests run while mu is held.
	secretsMu sync.Mutex
	secrets   []string
}

// connectTime is how long servers get to start and list their tools; agents
// wait 30 seconds for all of them.
var connectTime = 15 * time.Second

func New(cfg Config) *Proxy {
	return &Proxy{cfg: cfg, sessions: make(map[string]*Session)}
}

func (p *Proxy) Open(scope Scope) (*Session, error) {
	if len(scope.Servers)+len(scope.Internal) == 0 {
		return nil, errors.New("MCP session has no servers or tools")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{proxy: p, token: rand.Text(), scope: scope, ctx: ctx, cancel: cancel,
		upstreams: make(map[string]*upstream), tools: make(map[string]bool)}
	for name, spec := range scope.Servers {
		s.upstreams[name] = &upstream{spec: spec, readOnly: githubMCPHost(spec.URL)}
	}
	s.downstream = mcp.NewServer(&mcp.Implementation{Name: "slop-machine", Version: "1"},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}, HasTools: true})
	for _, tool := range scope.Internal {
		s.downstream.AddTool(&mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema}, s.internalHandler(tool))
	}
	s.downstream.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			// Close waits for the open calls, and a server may never answer one.
			ctx, end := context.WithCancel(ctx)
			defer end()
			defer context.AfterFunc(s.ctx, end)()
			if method == "tools/list" && len(s.upstreams) != 0 {
				s.refresh(ctx)
			}
			return next(ctx, method, req)
		}
	})
	s.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.downstream },
		&mcp.StreamableHTTPOptions{JSONResponse: true}) // Close ends its connections; an agent may think for long between two calls
	p.mu.Lock()
	p.sessions[s.token] = s
	p.mu.Unlock()
	return s, nil
}

func (s *Session) Token() string { return s.token }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.Lock()
	s := p.sessions[token]
	p.mu.Unlock()
	if token == "" || s == nil {
		http.Error(w, "MCP authorization required", http.StatusUnauthorized)
		return
	}
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	s.handler.ServeHTTP(w, r)
}

// refresh lists every upstream's tools and advertises them as server__tool.
// A server that can't be reached contributes no tools this time, and holds up
// neither the other servers nor the app's own tools for long.
func (s *Session) refresh(ctx context.Context) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, connectTime)
	defer cancel()
	var servers sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[string]bool)
	for server, u := range s.upstreams {
		servers.Go(func() {
			client, err := u.connect(ctx, s)
			if err != nil {
				return
			}
			for tool, err := range client.Tools(ctx, nil) {
				if err != nil {
					return
				}
				name := server + "__" + tool.Name
				public := &mcp.Tool{Name: name, Title: tool.Title, Description: tool.Description, InputSchema: tool.InputSchema, OutputSchema: tool.OutputSchema, Annotations: tool.Annotations}
				if !u.allows(public) || u.containsKnownSecret(public) {
					continue
				}
				if s.add(public, s.upstreamHandler(server, public)) {
					mu.Lock()
					seen[name] = true
					mu.Unlock()
				}
			}
		})
	}
	servers.Wait()
	for name := range s.tools {
		if !seen[name] {
			s.downstream.RemoveTools(name)
		}
	}
	s.tools = seen
}

// add registers one upstream tool. The SDK refuses a tool without an object
// input schema; that tool is left out instead of taking the session down.
func (s *Session) add(tool *mcp.Tool, handler mcp.ToolHandler) (added bool) {
	defer func() { _ = recover() }()
	s.downstream.AddTool(tool, handler)
	return true
}

func (s *Session) upstreamHandler(server string, public *mcp.Tool) mcp.ToolHandler {
	u, tool := s.upstreams[server], strings.TrimPrefix(public.Name, server+"__")
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if !u.allows(public) {
			return nil, errors.New(tool + " isn't a read-only GitHub tool, and agents can only read from GitHub")
		}
		client, err := u.connect(ctx, s)
		if err != nil {
			return nil, err
		}
		if activity := s.scope.Activity; activity != nil {
			defer activity(server)()
		}
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: request.Params.Arguments})
		if err != nil && u.containsKnownSecret(err.Error()) || err == nil && u.containsKnownSecret(result) {
			return nil, errors.New("the " + server + " server's answer contained one of its own secrets, so it wasn't passed on")
		}
		return result, err
	}
}

// allows reports whether agents may see and call the tool: on GitHub's MCP
// server only tools it marks read-only.
func (u *upstream) allows(tool *mcp.Tool) bool {
	return !u.readOnly || tool.Annotations != nil && tool.Annotations.ReadOnlyHint
}

// githubMCPHost covers every path on GitHub's MCP host.
func githubMCPHost(raw string) bool {
	endpoint, err := url.Parse(raw)
	return err == nil && strings.EqualFold(strings.TrimSuffix(endpoint.Hostname(), "."), "api.githubcopilot.com")
}

// containsKnownSecret reports whether value, as JSON, holds one of the
// upstream's stored secrets.
func (u *upstream) containsKnownSecret(value any) bool {
	u.secretsMu.Lock()
	secrets := u.secrets
	u.secretsMu.Unlock()
	if len(secrets) == 0 {
		return false
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return true
	}
	for _, secret := range secrets {
		quoted, _ := json.Marshal(secret)
		if bytes.Contains(encoded, quoted[1:len(quoted)-1]) {
			return true
		}
	}
	return false
}

// remember adds a stored value of eight characters or more; for a Bearer
// header, its bare token.
func (u *upstream) remember(value string) {
	if len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
		value = value[7:]
	}
	u.secretsMu.Lock()
	defer u.secretsMu.Unlock()
	if len(value) >= 8 && !slices.Contains(u.secrets, value) {
		u.secrets = append(u.secrets, value)
	}
}

func (s *Session) internalHandler(tool Internal) mcp.ToolHandler {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if tool.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, tool.Timeout)
			defer cancel()
		}
		arguments := request.Params.Arguments
		if len(arguments) == 0 {
			arguments = json.RawMessage("{}")
		}
		text, err := tool.Handle(ctx, arguments)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	}
}

func (u *upstream) connect(ctx context.Context, s *Session) (*mcp.ClientSession, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.client != nil {
		return u.client, nil
	}
	spec := u.spec
	if spec.Resolve != nil {
		resolved, err := spec.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		spec = resolved
		for _, values := range []map[string]string{spec.Env, spec.Headers} {
			for _, value := range values {
				u.remember(value)
			}
		}
	}
	var transport mcp.Transport
	if spec.URL != "" {
		client, err := s.httpClient(ctx, u, spec)
		if err != nil {
			return nil, err
		}
		transport = &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: client}
	} else {
		// command and args may use only the variables the server receives
		// anyway, such as $HOME; env values, often secrets, stay as written.
		command, args, err := expandCommand(spec.Command, spec.Args, os.LookupEnv)
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(command, args...)
		cmd.Dir = s.scope.CWD
		cmd.Env = os.Environ()
		for key, value := range spec.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		transport = &mcp.CommandTransport{Command: cmd}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "slop-machine", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { go s.refresh(s.ctx) },
	})
	connected, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	u.client = connected
	return connected, nil
}

type headerTransport struct {
	headers map[string]string
	base    http.RoundTripper
}

func (t headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for name, value := range t.headers {
		req.Header.Set(name, value)
	}
	return t.base.RoundTrip(req)
}

// oauthTransport remembers the OAuth token each request carried, so an answer
// that echoes it is withheld.
type oauthTransport struct {
	base http.RoundTripper
	u    *upstream
}

func (t oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if resp != nil && resp.Request != nil {
		t.u.remember(resp.Request.Header.Get("Authorization"))
	}
	return resp, err
}

func (s *Session) httpClient(ctx context.Context, u *upstream, spec Upstream) (*http.Client, error) {
	base := http.DefaultTransport
	if len(spec.Headers) == 0 && s.proxy.cfg.HTTPClient != nil {
		client, err := s.proxy.cfg.HTTPClient(ctx, spec.ID, spec)
		if err != nil {
			return nil, err
		}
		if client != nil {
			base = oauthTransport{base: client.Transport, u: u}
		}
	}
	return &http.Client{Transport: headerTransport{headers: maps.Clone(spec.Headers), base: base}}, nil
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.proxy.mu.Lock()
		delete(s.proxy.sessions, s.token)
		s.proxy.mu.Unlock()
		s.cancel()
		for downstream := range s.downstream.Sessions() {
			_ = downstream.Close()
		}
		for _, u := range s.upstreams {
			u.mu.Lock()
			if u.client != nil {
				s.closeErr = errors.Join(s.closeErr, u.client.Close())
			}
			u.mu.Unlock()
		}
	})
	return s.closeErr
}

func (p *Proxy) Close() error {
	p.mu.Lock()
	sessions := make([]*Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()
	var err error
	for _, s := range sessions {
		err = errors.Join(err, s.Close())
	}
	return err
}
