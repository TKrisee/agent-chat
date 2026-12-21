package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Config struct {
	Executable     string
	RequestTimeout time.Duration
	StallTimeout   time.Duration
	// ClaudeCapabilityDir is the private app directory holding the installed scope-probe receipt.
	ClaudeCapabilityDir string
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
	MCPProxy                                                *MCPProxy `json:"-"`
	CWD, DeveloperInstructions, Model, Effort, WritableRoot string
	Role                                                    string
	ReadRoots                                               []string
	WarmReadRoots                                           []string
	CompositeReadRoots                                      []string
	UseHomeFolder                                           bool
	Provider, ProjectID, AvoidProvider                      string
	// SkillPaths are the exact app-supplied files eligible for read evidence.
	SkillPaths                        []string
	Narrow, EffortExplicit, ReplyOnly bool
	DisableImages                     bool
	Image                             bool
	AllowWorkerNetwork                bool
	NoTools, AllowWeb                 bool
}

type TurnOptions struct {
	PlannedCheck *PlannedCheck
	RunID, Input string
	Schema       []byte
	Retry        bool
}

type Event struct {
	Kind, RunID, ThreadID, TurnID, Text, ItemID string
	Generation                                  uint64
	ExitCode                                    *int
	Data                                        []byte
	Outcome                                     string
	// SkillReads is deduplicated successful read evidence on EventEnd only. A nil slice means unobserved.
	SkillReads            []string
	GeneratedImages       []string
	GeneratedImageDigests map[string][32]byte
	Activity              *Activity
	Command               *CommandObservation
}

const (
	EventSession        = "session"
	EventActivity       = "activity"
	EventProgress       = "progress"
	EventCommand        = "command"
	EventPlan           = "plan"
	EventDiff           = "diff"
	EventFile           = "file"
	EventUsage          = "usage"
	EventLimit          = "limit"
	EventFinal          = "final"
	EventEnd            = "end"
	OutcomeCompleted    = "completed"
	OutcomeInterrupted  = "interrupted"
	OutcomeStalled      = "stalled"
	OutcomeLimited      = "limited"
	OutcomeFailed       = "failed"
	OutcomeDisconnected = "disconnected"
	OutcomeQuarantined  = "quarantined"
)

var (
	ErrTurnEnded  = errors.New("Codex turn is no longer active")
	ErrTurnActive = errors.New("channel already has an active turn")
	// ErrTurnNotDispatched reports a local failure before any turn/start RPC.
	ErrTurnNotDispatched = errors.New("turn was not dispatched")
	generation           atomic.Uint64
)

type Codex struct {
	w                *wire
	mu               sync.Mutex
	sessions         map[string]*session
	generation       uint64
	stall            time.Duration
	version          string
	benchmarkTimings bool
	imageHome        string
}

var _ Runner = (*Codex)(nil)

func NewCodex(ctx context.Context, config Config) (*Codex, error) {
	if config.Executable == "" {
		config.Executable = "codex"
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = 15 * time.Second
	}
	if config.StallTimeout <= 0 {
		config.StallTimeout = 5 * time.Minute
	}
	executable, err := exec.LookPath(config.Executable)
	if err != nil {
		return nil, err
	}
	versionCtx, cancel := context.WithTimeout(ctx, config.RequestTimeout)
	version, err := exec.CommandContext(versionCtx, executable, "--version").Output()
	cancel()
	if err != nil {
		return nil, fmt.Errorf("read Codex version: %w", err)
	}
	reportedVersion := strings.TrimSpace(string(version))
	if !supportedVersion(reportedVersion) {
		return nil, rejectedProviderVersion("Codex", MinimumCodexVersion, reportedVersion, versionPattern)
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, config.RequestTimeout)
	err = verifyCapabilities(probeCtx, executable)
	probeCancel()
	if err != nil {
		return nil, fmt.Errorf("Codex capability probe: %w", err)
	}
	imageHome := effectiveCodexHome()
	cmd := exec.Command(executable, "--disable", "plugins", "--disable", "hooks", "--disable", "apps", "--disable", "memories", "--enable", "skip_host_skill_discovery", "app-server", "--listen", "stdio://")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	w := &wire{
		cmd: cmd, stdin: stdin, stdout: stdout, pending: make(map[string]chan frame),
		dead: make(chan struct{}), exited: make(chan struct{}), timeout: config.RequestTimeout,
	}
	c := &Codex{w: w, sessions: make(map[string]*session), generation: generation.Add(1), stall: config.StallTimeout, version: reportedVersion, imageHome: imageHome, benchmarkTimings: os.Getenv("AGENTCHAT_BENCHMARK_TIMINGS") == "1"}
	go func() {
		w.read(stdout, c.notify)
		_ = cmd.Wait()
		c.mu.Lock()
		for _, s := range c.sessions {
			if s.active != nil {
				s.active.finishLocked(OutcomeDisconnected, ErrDisconnected.Error())
			}
			s.closed = true
		}
		clear(c.sessions)
		c.mu.Unlock()
		close(w.exited)
	}()
	if _, err := w.request(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "agent-chat", "version": "0.1.0"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := w.send(map[string]any{"method": "initialized", "params": struct{}{}}); err != nil {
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
	return opts.AllowWorkerNetwork && opts.Role == "worker" && opts.WritableRoot != "" && !opts.NoTools
}

func (opts SessionOptions) nativeWebEnabled() bool {
	return opts.AllowWeb && !opts.NoTools && (opts.Role == "lead" || opts.Role == "worker")
}

func (c *Codex) Open(ctx context.Context, opt SessionOptions) (Channel, error) {
	return c.open(ctx, opt, true)
}

func (c *Codex) open(ctx context.Context, opt SessionOptions, allowImages bool) (Channel, error) {
	cwd, err := ownedDirectory(opt.CWD)
	if err != nil {
		return nil, err
	}
	opt.CWD = cwd
	if opt.WritableRoot != "" {
		root, err := ownedDirectory(opt.WritableRoot)
		if err != nil {
			return nil, err
		}
		// With workspaceWrite the provider can always write the cwd. Requiring
		// equality keeps the whole command scope inside the one granted root.
		if root != cwd || root == string(filepath.Separator) {
			return nil, errors.New("writable root must be the owned working directory")
		}
		opt.WritableRoot = root
	}
	if len(opt.WarmReadRoots) != 0 && !c.WarmLinksVerified() {
		return nil, errors.New("Codex read-only warm links are not verified on this platform")
	}
	if err := validateCompositeReadRoots(opt); err != nil {
		return nil, err
	}
	home, err := validateWorkerWorkspace(&opt)
	if err != nil {
		return nil, err
	}
	if err := opt.validateMCPProxy(); err != nil {
		return nil, err
	}
	if opt.NoTools && (opt.WritableRoot != "" || len(opt.ReadRoots) != 0 || len(opt.SkillPaths) != 0) {
		return nil, errors.New("tool-free Codex turn cannot receive file scope or skills")
	}
	writableImageWorker := allowImages && opt.Role == "worker" && opt.WritableRoot != "" &&
		!opt.NoTools && !opt.ReplyOnly && !opt.DisableImages
	// Newer CLIs can change the host staging contract without changing the
	// event schema. Enable migration only for a verified native implementation.
	supportedImages := c.version == "codex-cli 0.177.1"
	if opt.Image {
		if !writableImageWorker {
			return nil, errors.New("Codex image generation requires a writable worker")
		}
		if !supportedImages {
			return nil, ErrImageVersion
		}
	}
	var images *imageScope
	instructions := opt.DeveloperInstructions
	if writableImageWorker && supportedImages {
		images, _ = prepareImageScope(c.imageHome, opt.CWD)
		if images != nil {
			instructions = withImageWorkspaceInstructions(instructions)
		}
	}
	if opt.Image && images == nil {
		return nil, ErrImageStaging
	}
	mcpConfig, err := c.threadMCPConfig(ctx, opt.CWD, opt.MCPProxy)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"cwd": opt.CWD, "ephemeral": true, "sandbox": "read-only", "approvalPolicy": "never",
		"developerInstructions": instructions,
	}
	config := map[string]any{"web_search": "disabled", "mcp_servers": mcpConfig}
	if opt.nativeWebEnabled() {
		config["web_search"] = "live"
	}
	features := map[string]bool{"image_generation": images != nil, "image_generation_animation": false}
	if opt.NoTools {
		features = toolFreeFeatures()
		features["image_generation"] = false
		features["image_generation_animation"] = false
	}
	config["features"] = features
	var scratch workerScratch
	if opt.WritableRoot != "" {
		scratch, err = reserveWorkerScratch(opt.CWD)
		if err != nil {
			return nil, err
		}
		config["shell_environment_policy"] = scratch.policy(home)
	}
	if opt.Model != "" {
		params["model"] = opt.Model
	}
	params["config"] = config
	result, err := c.w.request(ctx, "thread/start", params)
	if err != nil {
		return nil, opt.MCPProxy.safeError(err)
	}
	var opened resultIDs
	if err := json.Unmarshal([]byte(result), &opened); err != nil {
		return nil, err
	}
	id := opened.Thread.ID
	if id == "" {
		return nil, errors.New("Codex did not return a thread ID")
	}
	s := &session{c: c, id: id, opt: opt, scratch: scratch, skills: suppliedSkills(opt.SkillPaths)}
	if images != nil {
		if err := images.bindThread(id); err != nil {
			_, _ = c.w.request(ctx, "thread/unsubscribe", map[string]string{"threadId": id})
			if !opt.Image {
				return c.open(ctx, opt, false)
			}
			return nil, ErrImageStaging
		}
		s.images = images
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.w.dead:
		return nil, ErrDisconnected
	default:
	}
	if c.sessions[id] != nil {
		c.w.stop()
		return nil, errors.New("Codex returned duplicate thread ID")
	}
	c.sessions[id] = s
	return s, nil
}

type resultIDs struct {
	Thread, Turn struct{ ID string }
	TurnID       string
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
	scratch workerScratch
	c       *Codex
	id      string
	opt     SessionOptions
	active  *Turn
	closed  bool
	skills  skillScope
	images  *imageScope
}

func (s *session) Start(ctx context.Context, opt TurnOptions) (*Turn, error) {
	if opt.RunID == "" || opt.Input == "" {
		return nil, fmt.Errorf("%w: run ID and turn input are required", ErrTurnNotDispatched)
	}
	schema, err := s.c.w.schema(ctx, opt.Schema)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err)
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
	if err := s.scratch.create(); err != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: create private worker scratch: %w", ErrTurnNotDispatched, err)
	}
	events := make(chan Event, 512)
	t := &Turn{check: newCheckWindow(s.opt, opt.PlannedCheck), session: s, run: opt.RunID, schema: schema, Events: events, events: events, done: make(chan struct{}), started: make(chan struct{})}
	if c.benchmarkTimings {
		switch s.opt.Role {
		case "intake", "lead", "worker", "narrow", "narrow-ready", "routing":
			t.startedAt = time.Now()
			t.retry = opt.Retry
		}
	}
	s.active = t
	c.mu.Unlock()
	policy := map[string]any{"type": "readOnly", "networkAccess": false}
	if s.opt.WritableRoot != "" {
		policy = map[string]any{"type": "workspaceWrite", "networkAccess": s.opt.workerNetworkEnabled(), "writableRoots": []string{s.opt.WritableRoot}, "excludeSlashTmp": true, "excludeTmpdirEnvVar": true}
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
			t.quarantineLocked("turn start acknowledgement is unknown: " + err.Error())
		} else {
			t.finishLocked(OutcomeFailed, err.Error())
		}
		return nil, s.opt.MCPProxy.safeError(err)
	}
	if t.finished {
		return nil, ErrDisconnected
	}
	t.id = started.Turn.ID
	t.ready = true
	close(t.started)
	t.emitLocked(Event{Kind: EventSession})
	t.resetLocked()
	for _, f := range t.early {
		t.handleLocked(f)
	}
	t.early = nil
	return t, nil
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
			turn.quarantine("session closed before turn start could be confirmed")
			return err
		}
		if err := turn.Interrupt(ctx); err != nil && !errors.Is(err, ErrTurnEnded) {
			turn.quarantine("session closed before interruption was acknowledged: " + err.Error())
			return err
		}
		select {
		case <-turn.done:
		case <-ctx.Done():
			turn.quarantine("session closed without a terminal turn event")
			return ctx.Err()
		case <-s.c.w.dead:
			return ErrDisconnected
		}
	}
	_, err := s.c.w.request(ctx, "thread/unsubscribe", map[string]string{"threadId": s.id})
	return err
}
