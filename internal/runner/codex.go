package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"time"
)

type Config struct {
	Executable     string
	RequestTimeout time.Duration
	StallTimeout   time.Duration
	// TempOwner names the turns' TMPDIRs (checkscratch.Owner).
	TempOwner string
	// Private is an empty folder of the app for what only a session's own
	// process may read. Empty uses the system's temporary folder.
	Private string
}

type Runner interface {
	Open(context.Context, SessionOptions) (Channel, error)
	Close() error
}

type Channel interface {
	Start(context.Context, TurnOptions) (*Turn, error)
	Close(context.Context) error
}

type SessionOptions struct {
	MCPProxy *MCPProxy `json:"-"`
	// ToolTimeout is the longest an app tool of this session may take.
	ToolTimeout                                             time.Duration
	CWD, DeveloperInstructions, Model, Effort, WritableRoot string
	Role                                                    string
	ReadRoots                                               []string
	CompositeReadRoots                                      []string
	// GitData is where Git keeps its data for the working directory, in the
	// operator's repository. No command may write there.
	GitData []string
	// Cache is the project's folder for what package managers download, which
	// a worker's commands and its check share.
	Cache                              string
	UseHomeFolder                      bool
	Provider, ProjectID, AvoidProvider string
	// Exact asks for this model or none, also when it has no usage left.
	Exact                      bool
	Narrow, ReplyOnly          bool
	DisableImages              bool
	Image                      bool
	AllowWorkerNetwork         bool
	AllowOutsideWorkerCommands bool
	AllowWeb                   bool
	// KeepSession keeps a Claude session for the next one in the same folder,
	// until ForgetSession.
	KeepSession bool
}

type TurnOptions struct {
	Input  string
	Schema []byte
}

type Event struct {
	Kind, Text, ItemID    string
	Data                  []byte
	Outcome               string
	GeneratedImages       []string
	GeneratedImageDigests map[string][32]byte
	Activity              *Activity
}

const (
	EventActivity       = "activity"
	EventFinal          = "final"
	EventEnd            = "end"
	OutcomeCompleted    = "completed"
	OutcomeInterrupted  = "interrupted"
	OutcomeStalled      = "stalled"
	OutcomeLimited      = "limited"
	OutcomeFailed       = "failed"
	OutcomeDisconnected = "disconnected"
)

var (
	ErrTurnEnded  = errors.New("turn is no longer active")
	ErrTurnActive = errors.New("channel already has an active turn")
	// ErrTurnNotDispatched reports a local failure before any turn/start RPC.
	ErrTurnNotDispatched = errors.New("turn was not dispatched")
)

type Codex struct {
	w         *wire
	mu        sync.Mutex
	sessions  map[string]*session
	stall     time.Duration
	version   string
	imageHome string
	temp      string
}

var _ Runner = (*Codex)(nil)

func NewCodex(ctx context.Context, config Config) (*Codex, error) {
	executable, reportedVersion, err := probeCLI(ctx, &config, "Codex", "codex", codexVersion, MinimumCodexVersion)
	if err != nil {
		return nil, err
	}
	imageHome := effectiveCodexHome()
	proc, err := startLineProcess("codex", map[string]string{"provider": "codex", "version": reportedVersion}, executable, []string{"--disable", "plugins", "--disable", "hooks", "--disable", "apps", "--disable", "memories", "-c", "notify=[]", "app-server", "--listen", "stdio://"}, config.RequestTimeout, nil)
	if err != nil {
		return nil, err
	}
	w := &wire{lineProcess: proc, pending: make(map[string]chan frame)}
	c := &Codex{w: w, sessions: make(map[string]*session), stall: config.StallTimeout, version: reportedVersion, imageHome: imageHome, temp: config.TempOwner}
	proc.serve(func(stdout io.Reader) { w.read(stdout, c.notify) }, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, s := range c.sessions {
			if s.active != nil {
				s.active.finishLocked(OutcomeDisconnected, ErrDisconnected.Error())
			}
			if !s.closed {
				_ = s.scratch.close() // the app server has exited
			}
			s.closed = true
		}
		clear(c.sessions)
	})
	if _, err := w.request(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "slop-machine", "version": "0.1.0"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := w.writeLine(ctx, map[string]any{"method": "initialized", "params": struct{}{}}); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Codex) Available() bool {
	select {
	case <-c.w.dead:
		return false
	default:
		return true
	}
}

func (c *Codex) Version() string { return c.version }

func (c *Codex) Close() error {
	c.w.stop()
	<-c.w.exited
	return nil
}

func ownedDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("runner directory must be absolute")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("runner path is not a directory")
	}
	return real, nil
}

func (opts SessionOptions) workerNetworkEnabled() bool {
	return opts.AllowWorkerNetwork && opts.Role == "worker" && opts.WritableRoot != ""
}

func (opts SessionOptions) nativeWebEnabled() bool {
	return opts.AllowWeb && (opts.Role == "lead" || opts.Role == "worker")
}

func (c *Codex) Open(ctx context.Context, opt SessionOptions) (Channel, error) {
	home, err := opt.normalize()
	if err != nil {
		return nil, err
	}
	if opt.AllowOutsideWorkerCommands && opt.MCPProxy == nil {
		return nil, errors.New("commands outside the sandbox need the app's own tool")
	}
	writableImageWorker := opt.Role == "worker" && opt.WritableRoot != "" &&
		!opt.ReplyOnly && !opt.DisableImages
	if opt.Image && !writableImageWorker {
		return nil, errors.New("Codex image generation requires a writable worker")
	}
	var images *imageScope
	instructions := opt.DeveloperInstructions
	if writableImageWorker {
		images = prepareImageScope(c.imageHome, opt.CWD)
		if images != nil {
			instructions = withImageWorkspaceInstructions(instructions)
		}
	}
	if opt.Image && images == nil {
		return nil, ErrImageStaging
	}
	mcpConfig, err := c.threadMCPConfig(ctx, opt)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"cwd": opt.CWD, "ephemeral": true, "sandbox": "read-only", "approvalPolicy": "never",
		"developerInstructions": instructions,
	}
	// Codex would list the skills on this computer and its bundled ones. An
	// agent gets only the ones the app names in its instructions.
	config := map[string]any{"web_search": "disabled", "mcp_servers": mcpConfig,
		"skills": map[string]any{"include_instructions": false, "bundled": map[string]bool{"enabled": false}}}
	if opt.nativeWebEnabled() {
		config["web_search"] = "live"
	}
	// The app server started with the PATH of then, and a login shell would
	// put its own first.
	config["shell_environment_policy"] = map[string]any{"set": map[string]string{"PATH": launchExecutablePath()}}
	config["features"] = map[string]bool{"image_generation": images != nil, "image_generation_animation": false}
	var scratch *turnScratch
	keepScratch := false
	defer func() {
		if !keepScratch {
			_ = scratch.close()
		}
	}()
	if opt.WritableRoot != "" {
		scratch, err = newTurnScratch(c.temp, home, opt.Cache)
		if err != nil {
			return nil, err
		}
		config["shell_environment_policy"] = map[string]any{"inherit": "none", "set": scratch.env()}
		// Codex trusts a worktree of a repository the operator trusts, and
		// would take over settings an agent can change in it.
		config["projects"] = map[string]any{opt.CWD: map[string]any{"trust_level": "untrusted"}}
	}
	if opt.Model != "" {
		params["model"] = opt.Model
	}
	params["config"] = config
	result, err := c.w.request(ctx, "thread/start", params)
	if err != nil {
		return nil, err
	}
	var opened resultIDs
	if err := json.Unmarshal([]byte(result), &opened); err != nil {
		return nil, err
	}
	id := opened.Thread.ID
	if id == "" {
		return nil, errors.New("Codex did not return a thread ID")
	}
	s := &session{c: c, id: id, opt: opt, scratch: scratch}
	s.images = images
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.w.dead:
		return nil, ErrDisconnected
	default:
	}
	c.sessions[id] = s
	keepScratch = true
	return s, nil
}

type resultIDs struct {
	Thread, Turn struct{ ID string }
}

func (c *Codex) RateLimits(ctx context.Context) ([]byte, error) {
	result, err := c.w.request(ctx, "account/rateLimits/read", struct{}{})
	return []byte(result), err
}

func (c *Codex) Account(ctx context.Context) ([]byte, error) {
	result, err := c.w.request(ctx, "account/read", map[string]bool{"refreshToken": false})
	return []byte(result), err
}

func (c *Codex) Models(ctx context.Context) ([][]byte, error) {
	pages := make([][]byte, 0, 1)
	seen := make(map[string]bool)
	cursor := ""
	for {
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := c.w.request(ctx, "model/list", params)
		if err != nil {
			return nil, err
		}
		pages = append(pages, []byte(result))
		var page struct{ NextCursor string }
		if err := json.Unmarshal([]byte(result), &page); err != nil {
			return nil, err
		}
		cursor = page.NextCursor
		if cursor == "" {
			return pages, nil
		}
		if seen[cursor] {
			return nil, errors.New("Codex returned a repeated model cursor")
		}
		seen[cursor] = true
	}
}

type session struct {
	scratch *turnScratch
	c       *Codex
	id      string
	opt     SessionOptions
	active  *codexTurn
	closed  bool
	images  *imageScope
}

func (s *session) Start(ctx context.Context, opt TurnOptions) (*Turn, error) {
	schema, err := prepareTurn(ctx, opt)
	if err != nil {
		return nil, err
	}
	c := s.c
	c.mu.Lock()
	if s.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, ErrDisconnected)
	}
	if s.active != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, ErrTurnActive)
	}
	if err := s.scratch.prepare(); err != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: create private worker scratch: %w", ErrTurnNotDispatched, err)
	}
	t := &codexTurn{Turn: newTurn(s.scratch), session: s, started: make(chan struct{})}
	t.steer, t.interrupt = t.steerTurn, t.interruptTurn
	s.active = t
	c.mu.Unlock()
	policy := map[string]any{"type": "readOnly", "networkAccess": false}
	if s.opt.WritableRoot != "" {
		roots := append([]string{s.opt.WritableRoot}, s.scratch.writable()...)
		policy = map[string]any{"type": "workspaceWrite", "networkAccess": s.opt.workerNetworkEnabled(), "writableRoots": roots, "excludeSlashTmp": true, "excludeTmpdirEnvVar": true}
	}
	params := map[string]any{
		"threadId": s.id, "input": turnInput(opt.Input), "cwd": s.opt.CWD,
		"approvalPolicy": "never", "sandboxPolicy": policy, "outputSchema": json.RawMessage(schema),
	}
	if s.opt.Model != "" {
		params["model"] = s.opt.Model
	}
	if s.opt.Effort != "" {
		params["effort"] = s.opt.Effort
	}
	result, err := c.w.request(ctx, "turn/start", params)
	var started resultIDs
	if err == nil {
		err = json.Unmarshal([]byte(result), &started)
		if err == nil && started.Turn.ID == "" {
			err = errors.New("Codex did not return a turn ID")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if _, ok := err.(*providerError); !ok {
			t.disconnectLocked("turn start acknowledgement is unknown: " + err.Error())
		} else {
			t.finishLocked(OutcomeFailed, err.Error())
		}
		return nil, err
	}
	if t.finished {
		return nil, ErrDisconnected
	}
	t.id = started.Turn.ID
	t.ready = true
	close(t.started)
	t.resetLocked()
	for _, f := range t.early {
		t.handleLocked(f)
	}
	t.early = nil
	return t.Turn, nil
}

func turnInput(input string) []map[string]any {
	return []map[string]any{{"type": "text", "text": input, "text_elements": []any{}}}
}

func (s *session) Close(ctx context.Context) error {
	s.c.mu.Lock()
	if s.closed {
		s.c.mu.Unlock()
		return nil
	}
	s.closed = true
	turn := s.active
	s.c.mu.Unlock()
	defer func() {
		s.c.mu.Lock()
		delete(s.c.sessions, s.id)
		s.c.mu.Unlock()
	}()
	if turn != nil {
		if err := turn.awaitStarted(ctx); err != nil {
			turn.disconnect("session closed before turn start could be confirmed")
			return err
		}
		if err := turn.stopAndWait(ctx, "session closed", turn.disconnect); err != nil {
			return err
		}
	}
	thread := map[string]string{"threadId": s.id}
	if s.opt.WritableRoot != "" {
		// Ends what the session's commands left running, such as a server.
		if _, err := s.c.w.request(ctx, "thread/backgroundTerminals/clean", thread); err != nil {
			return err
		}
	}
	if _, err := s.c.w.request(ctx, "thread/unsubscribe", thread); err != nil {
		return err
	}
	return s.scratch.close()
}
