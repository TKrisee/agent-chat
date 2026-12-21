package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Claude opens isolated, ephemeral, structured-input CLI processes.
type Claude struct {
	executable, version          string
	requestTimeout, stallTimeout time.Duration
	writesVerified               bool
	identity                     os.FileInfo
	capabilityDir                string
	fingerprint                  string
	accountLimits                map[string]ClaudeRateObservation
	partialMessages              bool
	mu                           sync.Mutex
	closed                       bool
	channels                     map[*claudeChannel]bool
	probeMu                      sync.Mutex
	probeErr                     error
}

var _ Runner = (*Claude)(nil)

var claudeVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+) \(Claude Code\)$`)

// NewClaude probes local capabilities without opening a session or making a
// model request. The floor is the first restricted-mode release.
func NewClaude(ctx context.Context, config Config) (*Claude, error) {
	if config.Executable == "" {
		config.Executable = "claude"
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = 15 * time.Second
	}
	if config.StallTimeout <= 0 {
		config.StallTimeout = 5 * time.Minute
	}
	path, err := exec.LookPath(config.Executable)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	identity, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, config.RequestTimeout)
	defer cancel()
	output, err := exec.CommandContext(probe, path, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("read Claude version: %w", err)
	}
	version := strings.TrimSpace(string(output))
	if !claudeSupported(version) {
		return nil, rejectedProviderVersion("Claude Code", MinimumClaudeVersion, version, claudeVersion)
	}
	help, err := exec.CommandContext(probe, path, "--help").Output()
	if err != nil {
		return nil, fmt.Errorf("read Claude capabilities: %w", err)
	}
	for _, flag := range []string{"--restricted", "--strict-mcp-config", "--mcp-config", "--setting-sources", "--settings",
		"--input-format", "--output-format", "--replay-user-messages", "--json-schema", "--no-session-persistence",
		"--permission-mode", "--permission-prompts", "--tools", "--allowed-tools", "--add-dir", "--append-system-prompt", "--no-chrome", "--disable-slash-commands"} {
		if !bytes.Contains(help, []byte(flag)) {
			return nil, fmt.Errorf("Claude CLI missing %s", flag)
		}
	}
	c := &Claude{executable: path, version: version, requestTimeout: config.RequestTimeout, stallTimeout: config.StallTimeout,
		identity: identity, capabilityDir: config.ClaudeCapabilityDir, channels: make(map[*claudeChannel]bool),
		partialMessages: bytes.Contains(help, []byte("--include-partial-messages"))}
	if err := c.verifyIdentity(); err != nil {
		return nil, err
	}
	if c.capabilityDir != "" {
		c.fingerprint, err = claudeFingerprint(path)
		if err != nil {
			return nil, err
		}
		if err := c.verifyIdentity(); err != nil {
			return nil, err
		}
		c.writesVerified = c.readWriteReceipt()
	}
	return c, nil
}

const MinimumClaudeVersion = "2.1.248"

func claudeSupported(version string) bool {
	return claudeVersionAtLeast(version, [3]int{2, 1, 248})
}

func claudeVersionAtLeast(version string, minimum [3]int) bool {
	parts := claudeVersion.FindStringSubmatch(version)
	if len(parts) != 4 {
		return false
	}
	for i, floor := range minimum {
		value, err := strconv.Atoi(parts[i+1])
		if err != nil {
			return false
		}
		if value != floor {
			return value > floor
		}
	}
	return true
}

func (c *Claude) Available() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

// SignedIn uses the CLI's read-only status endpoint and discards all fields
// except the account's presence.
func (c *Claude) SignedIn(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, c.executable, "auth", "status", "--json").Output()
	var status struct{ LoggedIn *bool }
	if json.Unmarshal(output, &status) != nil || status.LoggedIn == nil {
		if err != nil {
			return false, errors.New("Claude sign-in status unavailable")
		}
		return false, errors.New("Claude sign-in status unknown")
	}
	return *status.LoggedIn, nil
}

func (c *Claude) Version() string      { return c.version }
func (c *Claude) WritesVerified() bool { return c.hasWriteProof() && c.verifyIdentity() == nil }

// VerifiedExecutable returns the same canonical executable used for turns,
// after rechecking its installation identity.
func (c *Claude) VerifiedExecutable() (string, error) {
	if err := c.verifyIdentity(); err != nil {
		return "", err
	}
	return c.executable, nil
}

func (c *Claude) verifyIdentity() error {
	current, err := os.Stat(c.executable)
	if err != nil {
		return err
	}
	if !os.SameFile(c.identity, current) || c.identity.Size() != current.Size() || !c.identity.ModTime().Equal(current.ModTime()) {
		return errors.New("Claude executable changed after capability verification")
	}
	return nil
}

// ClaudeRateObservation is a native event with its local receipt time.
type ClaudeRateObservation struct {
	RateLimits json.RawMessage `json:"rateLimits"`
	ObservedAt time.Time       `json:"observedAt"`
}

// AccountRateLimits returns independent account-wide native observations.
func (c *Claude) AccountRateLimits() []ClaudeRateObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []ClaudeRateObservation
	for _, bucket := range []string{"five_hour", "seven_day", "credits_required"} {
		if observed, ok := c.accountLimits[bucket]; ok {
			observed.RateLimits = append(json.RawMessage(nil), observed.RateLimits...)
			out = append(out, observed)
		}
	}
	return out
}

func (c *Claude) Open(ctx context.Context, opts SessionOptions) (Channel, error) {
	return c.open(ctx, opts, false)
}

func (c *Claude) open(ctx context.Context, opts SessionOptions, trial bool) (Channel, error) {
	if opts.Image {
		return nil, errors.New("Claude does not support native image generation")
	}
	if err := opts.validateMCPProxy(); err != nil {
		return nil, err
	}
	if opts.NoTools && (opts.WritableRoot != "" || len(opts.ReadRoots) != 0 || len(opts.SkillPaths) != 0) {
		return nil, errors.New("tool-free Claude turn cannot receive file scope or skills")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cwd, err := ownedDirectory(opts.CWD)
	if err != nil {
		return nil, err
	}
	opts.CWD = cwd
	if opts.WritableRoot != "" {
		if !trial && !c.WritesVerified() {
			return nil, errors.New("Claude write scope has not passed the installed boundary probe")
		}
		root, err := ownedDirectory(opts.WritableRoot)
		if err != nil {
			return nil, err
		}
		if root != cwd || root == string(filepath.Separator) || strings.ContainsAny(root, "*?[]()\\\n\r") {
			return nil, errors.New("Claude writable root must be its owned working directory")
		}
		opts.WritableRoot = root
	}
	if len(opts.WarmReadRoots) != 0 && !c.WarmLinksVerified() {
		return nil, errors.New("Claude read-only warm links are not verified on this platform and CLI")
	}
	if opts.UseHomeFolder && !claudeVersionAtLeast(c.version, [3]int{2, 1, 353}) {
		return nil, errors.New("operator home requires a verified Claude shell environment")
	}
	if err := validateCompositeReadRoots(opts); err != nil {
		return nil, err
	}
	opts.ReadRoots = append(append([]string(nil), opts.ReadRoots...), opts.CompositeReadRoots...)
	home, err := validateWorkerWorkspace(&opts)
	if err != nil {
		return nil, err
	}
	if opts.UseHomeFolder && !opts.workerNetworkEnabled() {
		return nil, errors.New("operator home requires a sandboxed Claude worker shell")
	}
	switch opts.Effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return nil, errors.New("unsupported Claude effort")
	}
	roots := make([]string, 0, len(opts.ReadRoots))
	for _, path := range opts.ReadRoots {
		real, err := ownedDirectory(path)
		if err != nil {
			return nil, err
		}
		if real == cwd {
			continue
		}
		if real == string(filepath.Separator) || strings.ContainsAny(real, "*?[]()\\\n\r") {
			return nil, errors.New("invalid Claude read grant")
		}
		if opts.WritableRoot != "" && (pathContains(real, cwd) || pathContains(cwd, real)) {
			return nil, errors.New("Claude read grant overlaps its writable root")
		}
		roots = append(roots, real)
	}
	opts.ReadRoots = roots
	privateMCP, err := writePrivateMCPConfig(opts.MCPProxy)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.Join(ErrDisconnected, privateMCP.remove())
	}
	s := &claudeChannel{parent: c, opts: opts, home: home, privateMCP: privateMCP, skills: suppliedSkills(opts.SkillPaths), generation: generation.Add(1), dead: make(chan struct{}), exited: make(chan struct{})}
	c.channels[s] = true
	return s, nil
}

func pathContains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c *Claude) Close() error {
	c.mu.Lock()
	c.closed = true
	channels := make([]*claudeChannel, 0, len(c.channels))
	for s := range c.channels {
		channels = append(channels, s)
	}
	c.mu.Unlock()
	var combined error
	for _, s := range channels {
		ctx, cancel := context.WithTimeout(context.Background(), c.requestTimeout)
		combined = errors.Join(combined, s.Close(ctx))
		cancel()
	}
	return combined
}

type claudeChannel struct {
	privateMCP    *privateMCPConfig
	parent        *Claude
	opts          SessionOptions
	generation    uint64
	mu            sync.Mutex
	writeMu       sync.Mutex
	closed        bool
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	stdout        io.ReadCloser
	dead, exited  chan struct{}
	stopOnce      sync.Once
	schema        []byte
	plannedScript *claudeCheckScript
	home          string
	shellScratch  *claudeShellScratch
	sessionID     string
	seq           uint64
	active        *claudeRun
	diagnostic    claudeDiagnostic
	skills        skillScope
}

type claudeRun struct {
	check                                checkWindow
	bashObservations                     map[string]claudeBashObservation
	turn                                 *Turn
	id, run                              string
	events                               chan Event
	retry, limited, interrupted, stalled bool
	timer                                *time.Timer
	deadline                             time.Time
	steer, control                       *claudeAck
	skillTools                           map[string]string
	activityTools                        map[string]Activity
	working                              bool
	skillReads                           skillReads
}

type claudeAck struct {
	id   string
	done chan struct{}
	err  error
}

func (a *claudeAck) resolve(err error) {
	a.err = err
	close(a.done)
}

func (s *claudeChannel) args(schema []byte) ([]string, error) {
	tools := "Read,Glob,Grep"
	allow := []string{"Read", "Glob", "Grep"}
	if s.opts.NoTools {
		tools = ""
		allow = []string{}
	}
	deny := []string{"Read(./.git)", "Read(./.git/**)", "Read(./.env*)", "Read(~/.claude/**)", "Read(~/.claude.json)",
		"Edit(./.git)", "Edit(./.git/**)", "Edit(./.claude/**)"}
	if s.opts.WritableRoot != "" {
		tools += ",Edit,Write"
		// Claude applies Edit(path) rules to every built-in file writer.
		allow = append(allow, "Edit(/"+s.opts.WritableRoot+"/**)")
		for _, root := range append(append([]string(nil), s.opts.ReadRoots...), s.opts.WarmReadRoots...) {
			deny = append(deny, "Edit(/"+root+")", "Edit(/"+root+"/**)")
		}
	}
	if s.opts.nativeWebEnabled() {
		tools += ",WebSearch,WebFetch"
		allow = append(allow, "WebSearch", "WebFetch")
	}
	mcpConfig := `{"mcpServers":{}}`
	if s.privateMCP != nil {
		mcpConfig = s.privateMCP.path
		allow = append(allow, "mcp__"+mcpProxyName+"__*")
		dir := "/" + s.privateMCP.dir
		deny = append(deny, "Read("+dir+"/**)", "Read("+dir+")", "Edit("+dir+"/**)", "Edit("+dir+")")
	}
	settingsObject := map[string]any{"disableAllHooks": true}
	if s.opts.workerNetworkEnabled() {
		tools += ",Bash"
		protectedWrites := []string{filepath.Join(s.opts.WritableRoot, ".git"), filepath.Join(s.opts.WritableRoot, ".claude")}
		protectedWrites = append(protectedWrites, s.opts.ReadRoots...)
		protectedWrites = append(protectedWrites, s.opts.WarmReadRoots...)
		filesystem := map[string]any{}
		var scratchWrites []string
		if shell := s.shellScratch; shell != nil {
			protectedWrites = append(protectedWrites, shell.private)
			scratchWrites = append(scratchWrites, shell.writable)
			dir := "/" + shell.private
			deny = append(deny, "Edit("+dir+")", "Edit("+dir+"/**)")
		}
		if s.privateMCP != nil {
			protectedWrites = append(protectedWrites, s.privateMCP.dir)
			filesystem["denyRead"] = []string{s.privateMCP.dir}
		}
		if check := s.plannedScript; check != nil {
			allow = append(allow, "Bash("+check.invocation+")")
			protectedWrites = append(protectedWrites, filepath.Join(check.root, "private"))
			scratchWrites = append(scratchWrites, filepath.Join(check.root, "scratch"))
		}
		if len(scratchWrites) != 0 {
			filesystem["allowWrite"] = scratchWrites
		}
		filesystem["denyWrite"] = protectedWrites
		settingsObject["sandbox"] = map[string]any{
			"enabled": true, "failIfUnavailable": true, "allowUnsandboxedCommands": false,
			"autoAllowBashIfSandboxed": true,
			"network":                  map[string]any{"allowedDomains": []string{"*"}},
			"filesystem":               filesystem,
		}
	}
	settingsObject["permissions"] = map[string]any{"allow": allow, "deny": deny}
	settings, err := json.Marshal(settingsObject)
	if err != nil {
		return nil, err
	}
	args := []string{"-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json", "--replay-user-messages",
		"--no-session-persistence", "--restricted", "--strict-mcp-config", "--mcp-config", mcpConfig,
		"--setting-sources", "", "--settings", string(settings), "--disable-slash-commands", "--no-chrome",
		"--permission-mode", "dontAsk", "--permission-prompts", "none", "--tools", tools, "--json-schema", string(schema)}
	if s.parent.partialMessages {
		args = append(args, "--include-partial-messages")
	}
	if s.opts.DeveloperInstructions != "" {
		args = append(args, "--append-system-prompt", s.opts.DeveloperInstructions)
	}
	if s.opts.Model != "" {
		args = append(args, "--model", s.opts.Model)
	}
	if s.opts.Effort != "" {
		args = append(args, "--effort", s.opts.Effort)
	}
	for _, root := range s.opts.ReadRoots {
		args = append(args, "--add-dir", root)
	}
	return args, nil
}

func (s *claudeChannel) startLocked(schema []byte, check checkWindow) error {
	if s.opts.workerNetworkEnabled() && s.shellScratch == nil {
		scratch, err := newClaudeShellScratch(s.home)
		if err != nil {
			return err
		}
		s.shellScratch = scratch
	}
	if err := s.parent.verifyIdentity(); err != nil {
		return err
	}
	args, err := s.args(schema)
	if err != nil {
		return err
	}
	cmd := exec.Command(s.parent.executable, args...)
	if s.opts.workerNetworkEnabled() {
		ownProcessGroup(cmd)
	}
	cmd.Dir = s.opts.CWD
	cmd.Stderr = &s.diagnostic
	// Authentication stays with the operator's configured CLI. Restricted mode,
	// explicit tools and strict MCP settings do not load local project settings.
	for _, value := range os.Environ() {
		name, _, _ := strings.Cut(value, "=")
		if check.timeout > 0 && (name == "BASH_DEFAULT_TIMEOUT_MS" || name == "BASH_MAX_TIMEOUT_MS" || name == "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS") {
			continue
		}
		switch name {
		case "CLAUDE_ENV_FILE", "CLAUDE_CODE_DISABLE_AUTO_MEMORY":
			continue
		case "ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL":
			if s.opts.Model != "" {
				continue
			}
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
	if s.shellScratch != nil {
		cmd.Env = append(cmd.Env, "CLAUDE_ENV_FILE="+s.shellScratch.envFile)
	}
	if check.timeout > 0 {
		cmd.Env = append(cmd.Env, "BASH_DEFAULT_TIMEOUT_MS=120000",
			fmt.Sprintf("BASH_MAX_TIMEOUT_MS=%d", max(10*time.Minute, check.timeout).Milliseconds()),
			"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1")
	}
	if effort := s.opts.Effort; effort != "" {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_EFFORT_LEVEL="+effort, "CLAUDE_CODE_DISABLE_ULTRATHINK=1")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return err
	}
	s.cmd, s.stdin, s.stdout, s.schema = cmd, stdin, stdout, bytes.Clone(schema)
	go s.read()
	return nil
}

func (s *claudeChannel) Start(ctx context.Context, opts TurnOptions) (*Turn, error) {
	beforeDispatch := func(err error) (*Turn, error) { return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err) }
	if opts.RunID == "" || opts.Input == "" {
		return beforeDispatch(errors.New("run ID and turn input are required"))
	}
	if err := ctx.Err(); err != nil {
		return beforeDispatch(err)
	}
	schema, err := (&wire{}).schema(ctx, opts.Schema)
	if err != nil {
		return beforeDispatch(err)
	}
	id, err := claudeMessageID()
	if err != nil {
		return beforeDispatch(err)
	}
	message := claudeUser(id, opts.Input)
	encoded, err := json.Marshal(message)
	if err != nil {
		return beforeDispatch(err)
	}
	if len(encoded) >= maxFrame {
		return beforeDispatch(errors.New("Claude input is too large"))
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return beforeDispatch(ErrDisconnected)
	}
	if s.active != nil {
		s.mu.Unlock()
		return beforeDispatch(ErrTurnActive)
	}
	check := newCheckWindow(s.opts, opts.PlannedCheck)
	if (s.plannedScript == nil && opts.PlannedCheck != nil) ||
		(s.plannedScript != nil && (s.plannedScript.revoked || check.timeout == 0 || check.command != s.plannedScript.command)) {
		s.mu.Unlock()
		return beforeDispatch(ErrChannelPolicyChanged)
	}
	if s.cmd == nil {
		if err := s.startLocked(schema, check); err != nil {
			s.mu.Unlock()
			return beforeDispatch(err)
		}
	} else if !bytes.Equal(schema, s.schema) {
		s.mu.Unlock()
		return beforeDispatch(errors.New("Claude output schema changed; open a fresh channel"))
	}
	s.seq++
	events := make(chan Event, 512)
	r := &claudeRun{check: check, id: fmt.Sprintf("claude-turn-%d", s.seq), run: opts.RunID, events: events, retry: opts.Retry}
	r.turn = &Turn{Events: events, done: make(chan struct{})}
	r.turn.steerAdapter = func(ctx context.Context, input string) error { return s.steer(ctx, r, input) }
	r.turn.interruptAdapter = func(ctx context.Context) error { return s.interrupt(ctx, r) }
	s.active = r
	s.emitLocked(r, Event{Kind: EventSession})
	s.resetLocked(r)
	s.mu.Unlock()
	if err := s.send(ctx, message); err != nil {
		s.failUnconfirmed(r, "Claude turn delivery could not be confirmed")
		return nil, err
	}
	return r.turn, nil
}

func claudeMessageID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:]), nil
}

func claudeUser(id, input string) map[string]any {
	return map[string]any{"type": "user", "uuid": id, "parent_tool_use_id": nil, "message": map[string]string{"role": "user", "content": input}}
}

func (s *claudeChannel) send(ctx context.Context, message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) >= maxFrame {
		return errors.New("Claude input is too large")
	}
	ctx, cancel := context.WithTimeout(ctx, s.parent.requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		select {
		case <-s.dead:
			done <- ErrDisconnected
			return
		default:
		}
		_, err := s.stdin.Write(append(data, '\n'))
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		s.stop()
		return ctx.Err()
	case <-s.dead:
		return ErrDisconnected
	}
}

func (s *claudeChannel) stop() {
	s.stopOnce.Do(func() {
		close(s.dead)
		if s.cmd == nil {
			return
		}
		_ = s.stdin.Close()
		stopProcess(s.cmd)
		_ = s.stdout.Close()
	})
}

func (s *claudeChannel) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.parent.requestTimeout)
	defer cancel()
	s.mu.Lock()
	s.closed = true
	active, started := s.active, s.cmd != nil
	s.mu.Unlock()
	if active != nil {
		if err := s.interrupt(ctx, active); err != nil && !errors.Is(err, ErrTurnEnded) {
			s.failUnconfirmed(active, "Claude close could not confirm interruption")
		}
		select {
		case <-active.turn.done:
		case <-ctx.Done():
			s.failUnconfirmed(active, "Claude close timed out")
		}
	}
	s.stop()
	if started {
		select {
		case <-s.exited:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.parent.mu.Lock()
	delete(s.parent.channels, s)
	s.parent.mu.Unlock()
	return errors.Join(s.plannedScript.remove(), s.privateMCP.remove(), s.shellScratch.remove())
}

func (s *claudeChannel) read() {
	scanner := bufio.NewScanner(s.stdout)
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	class := "missing-terminal"
	for scanner.Scan() {
		var event claudeFrame
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			class = "invalid-json-frame"
			break
		}
		s.consume(event)
	}
	if scanner.Err() != nil {
		class = "stdout-read-failed"
	}
	s.stop()
	_ = s.cmd.Wait()
	_ = s.plannedScript.remove()
	_ = s.privateMCP.remove()
	_ = s.shellScratch.remove()
	if diagnostic := s.diagnostic.category(); diagnostic != "" {
		class = diagnostic
	}
	s.mu.Lock()
	s.closed = true
	if s.active != nil {
		s.finishLocked(s.active, OutcomeDisconnected, "Claude stream ended without a terminal result ("+class+")")
	}
	s.mu.Unlock()
	close(s.exited)
}
