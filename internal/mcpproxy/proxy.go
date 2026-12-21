package mcpproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Config struct {
	// HTTPClient supplies app-owned refresh-only authentication for one
	// configured upstream. It must not start interactive authorization.
	HTTPClient func(context.Context, string, Upstream) (*http.Client, error)
}

type Upstream struct {
	ID, Command, URL string
	Args             []string
	Env, Headers     map[string]string
}

type Scope struct {
	ProjectID, Role, CWD string
	Servers              map[string]Upstream
	// Internal tools are served by the app itself under their bare name, next
	// to the namespaced upstream tools.
	Internal []Internal
	Activity func(server, tool string, active bool)
}

// Internal is an app-served tool. Handle returns the text the agent sees; an
// error is returned to the agent as a tool error, not a protocol failure.
type Internal struct {
	Name, Description string
	InputSchema       map[string]any
	Timeout           time.Duration
	Handle            func(ctx context.Context, arguments json.RawMessage) (string, error)
}

// InternalServer is the activity name reported for app-served tools.
const InternalServer = "agentchat"

type Proxy struct {
	cfg      Config
	mu       sync.Mutex
	closed   bool
	sessions map[[32]byte]*Session
}

type Session struct {
	proxy      *Proxy
	token      string
	key        [32]byte
	scope      Scope
	cwdInfo    os.FileInfo
	ctx        context.Context
	cancel     context.CancelFunc
	downstream *mcp.Server
	handler    http.Handler
	upstreams  map[string]*upstreamSession
	internal   map[string]Internal
	registryMu sync.Mutex
	tools      map[string]toolRoute
	refreshMu  sync.Mutex
	changed    chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

func New(cfg Config) *Proxy {
	return &Proxy{cfg: cfg, sessions: make(map[[32]byte]*Session)}
}

func (p *Proxy) Open(scope Scope) (*Session, error) {
	if scope.ProjectID == "" || (scope.Role != "lead" && scope.Role != "worker") || len(scope.Servers)+len(scope.Internal) == 0 {
		return nil, errors.New("MCP requires an approved project and role")
	}
	cwd, err := verifiedCWD(scope.CWD)
	if err != nil {
		return nil, err
	}
	scope.CWD = cwd
	cwdInfo, err := os.Stat(cwd)
	if err != nil || !cwdInfo.IsDir() {
		return nil, errors.New("unavailable MCP working directory")
	}
	token := rand.Text()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{proxy: p, token: token, key: sha256.Sum256([]byte(token)), scope: scope, cwdInfo: cwdInfo, ctx: ctx, cancel: cancel,
		upstreams: make(map[string]*upstreamSession), internal: make(map[string]Internal), tools: make(map[string]toolRoute), changed: make(chan struct{}, 1)}
	for _, tool := range scope.Internal {
		if !validName(tool.Name) || strings.Contains(tool.Name, "__") || tool.Handle == nil || tool.InputSchema == nil {
			cancel()
			return nil, errors.New("invalid app MCP tool")
		}
		if _, duplicate := s.internal[tool.Name]; duplicate {
			cancel()
			return nil, errors.New("duplicate app MCP tool")
		}
		s.internal[tool.Name] = tool
	}
	s.scope.Internal = nil
	for name, spec := range scope.Servers {
		if !validRegistration(name, spec) {
			cancel()
			return nil, errors.New("invalid MCP upstream registration")
		}
		s.upstreams[name] = &upstreamSession{spec: cloneUpstream(spec)}
	}
	// Keep one private SDK handler and its MCP session IDs per authorization.
	s.scope.Servers = nil
	s.downstream = mcp.NewServer(&mcp.Implementation{Name: "agentchat", Version: "1"},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}, HasTools: true})
	s.downstream.AddReceivingMiddleware(s.receive)
	s.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.downstream },
		&mcp.StreamableHTTPOptions{JSONResponse: true, SessionTimeout: 10 * time.Minute})
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		cancel()
		return nil, errors.New("MCP proxy is closed")
	}
	p.sessions[s.key] = s
	go s.refreshChanged()
	return s, nil
}

func (s *Session) Token() string { return s.token }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !loopbackHost(r.Host) || !loopbackHost(r.RemoteAddr) {
		http.Error(w, "Loopback MCP only", http.StatusForbidden)
		return
	}
	if r.Header.Get("Origin") != "" {
		http.Error(w, "Browser origin is not allowed on the MCP transport", http.StatusForbidden)
		return
	}
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || value == "" || len(value) > 128 || len(r.Header.Values("Authorization")) != 1 {
		http.Error(w, "MCP authorization required", http.StatusUnauthorized)
		return
	}
	p.mu.Lock()
	s := p.sessions[sha256.Sum256([]byte(value))]
	p.mu.Unlock()
	if s == nil || s.ctx.Err() != nil {
		http.Error(w, "MCP authorization required", http.StatusUnauthorized)
		return
	}
	if !s.sameCWD() {
		http.Error(w, "MCP working directory changed", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	r = r.Clone(ctx)
	r.Header.Del("Authorization")
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	}
	w.Header().Set("Cache-Control", "no-store")
	s.handler.ServeHTTP(w, r)
}

func loopbackHost(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func verifiedCWD(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("invalid MCP working directory")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical == string(filepath.Separator) {
		return "", errors.New("unavailable MCP working directory")
	}
	return canonical, nil
}

func (s *Session) sameCWD() bool {
	canonical, err := verifiedCWD(s.scope.CWD)
	if err != nil || canonical != s.scope.CWD {
		return false
	}
	info, err := os.Stat(canonical)
	return err == nil && info.IsDir() && os.SameFile(s.cwdInfo, info)
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.proxy.mu.Lock()
		delete(s.proxy.sessions, s.key)
		s.proxy.mu.Unlock()
		s.cancel()
		for downstream := range s.downstream.Sessions() {
			_ = downstream.Close()
		}
		for _, upstream := range s.upstreams {
			s.closeErr = errors.Join(s.closeErr, upstream.close())
		}
	})
	return s.closeErr
}

func (p *Proxy) Close() error {
	p.mu.Lock()
	p.closed = true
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
