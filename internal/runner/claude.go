package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/platform"
)

// Claude opens isolated, ephemeral, structured-input CLI processes.
type Claude struct {
	executable, version          string
	temp, private                string
	requestTimeout, stallTimeout time.Duration
	mu                           sync.Mutex
	closed                       bool
	channels                     map[*claudeChannel]bool
}

var _ Runner = (*Claude)(nil)

// ErrClaudeFromNPM is Claude Code as npm installs it on Windows: a command
// file, and one takes no more than 8,191 characters. A Lead's turn has more.
var ErrClaudeFromNPM = errors.New("Claude Code from npm can't take an agent's instructions on Windows. Install it with `irm https://claude.ai/install.ps1 | iex` in PowerShell and restart Slop Machine.")

// nativeClaude finds the claude.exe of Claude's own installer, which leaves
// one from npm in place and its own folder out of the PATH. It is empty if
// there is none.
func nativeClaude() string {
	home, _ := os.UserHomeDir()
	for _, file := range []string{"claude.exe", filepath.Join(home, ".local", "bin", "claude.exe")} {
		if path, err := exec.LookPath(file); err == nil {
			return path
		}
	}
	return ""
}

// NewClaude probes local capabilities without opening a session or making a
// model request.
func NewClaude(ctx context.Context, config Config) (*Claude, error) {
	if runtime.GOOS == "windows" && config.Executable == "" {
		config.Executable = nativeClaude()
	}
	path, version, err := probeCLI(ctx, &config, "Claude Code", "claude", claudeVersion, MinimumClaudeVersion)
	if err == nil && strings.EqualFold(filepath.Ext(path), ".cmd") {
		err = ErrClaudeFromNPM
	}
	if err != nil {
		return nil, err
	}
	return &Claude{executable: path, version: version, temp: config.TempOwner, private: config.Private, requestTimeout: config.RequestTimeout, stallTimeout: config.StallTimeout,
		channels: make(map[*claudeChannel]bool)}, nil
}

func (c *Claude) Available() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *Claude) Version() string { return c.version }

// Account asks Claude Code for its models and sign-in, the answer to
// initialize, and for the account's usage. No model turn runs. An answer that
// doesn't come is empty.
func (c *Claude) Account(ctx context.Context) (account, usage json.RawMessage) {
	cmd := exec.CommandContext(ctx, c.executable, "-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
		"--no-session-persistence", "--restricted", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--setting-sources", "", "--disable-slash-commands", "--no-chrome", "--tools", "")
	// Claude Code answers what it was asked and ends with its input.
	// skip_behaviors leaves out a scan of the operator's past sessions.
	cmd.Stdin = strings.NewReader(`{"type":"control_request","request_id":"account","request":{"subtype":"initialize"}}
{"type":"control_request","request_id":"usage","request":{"subtype":"get_usage","skip_behaviors":true}}
`)
	cmd.Dir, cmd.WaitDelay = os.TempDir(), time.Second
	output, _ := cmd.Output()
	for line := range bytes.Lines(output) {
		var frame claudeFrame
		if json.Unmarshal(line, &frame) != nil || frame.Response.Subtype != "success" {
			continue
		}
		switch frame.Response.RequestID {
		case "account":
			account = frame.Response.Response
		case "usage":
			usage = frame.Response.Response
		}
	}
	return account, usage
}

func (c *Claude) Open(ctx context.Context, opts SessionOptions) (Channel, error) {
	if opts.Image {
		return nil, errors.New("Claude does not support native image generation")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home, err := opts.normalize()
	if err != nil {
		return nil, err
	}
	cwd := opts.CWD
	if opts.WritableRoot != "" && strings.ContainsAny(claudeRulePath(cwd), "*?[]()\\\n\r") {
		return nil, errors.New("Claude writable root must be a plain path")
	}
	opts.ReadRoots = append(append([]string(nil), opts.ReadRoots...), opts.CompositeReadRoots...)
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
		if real == filepath.Dir(real) || strings.ContainsAny(claudeRulePath(real), "*?[]()\\\n\r") {
			return nil, errors.New("invalid Claude read grant")
		}
		if opts.WritableRoot != "" && (platform.Inside(real, cwd) || platform.Inside(cwd, real)) {
			return nil, errors.New("Claude read grant overlaps its writable root")
		}
		roots = append(roots, real)
	}
	opts.ReadRoots = roots
	private, err := writePrivateConfig(c.private, opts)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.Join(ErrDisconnected, private.remove())
	}
	s := &claudeChannel{parent: c, opts: opts, home: home, private: private}
	c.channels[s] = true
	return s, nil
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
	private      privateConfig
	parent       *Claude
	opts         SessionOptions
	mu           sync.Mutex
	startMu      sync.Mutex
	closed       bool
	resumed      bool // goes on with a kept session
	proc         *lineProcess
	schema       []byte
	home         string
	shellScratch *turnScratch
	active       *claudeRun
	stderr       platform.Tail // the CLI's own words when its stream ends early
}

// claudeRun is a Turn on a Claude CLI process.
type claudeRun struct {
	*Turn
	limited, interrupted bool
	steered              []*claudeSteer
	ctx                  context.Context
	control              *claudeAck
	activityTools        map[string]Activity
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
	deny := []string{"Read(./.git)", "Read(./.git/**)", "Read(./.env*)", "Read(~/.claude/**)", "Read(~/.claude.json)",
		"Edit(./.git)", "Edit(./.git/**)", "Edit(./.claude/**)"}
	for _, root := range s.opts.ReadRoots {
		deny = append(deny, "Read(/"+claudeRulePath(root)+"/**/.env*)")
	}
	if s.opts.WritableRoot != "" {
		tools += ",Edit,Write"
		// Claude applies Edit(path) rules to every built-in file writer.
		allow = append(allow, "Edit(/"+claudeRulePath(s.opts.WritableRoot)+"/**)")
		for _, root := range s.opts.ReadRoots {
			rule := claudeRulePath(root)
			deny = append(deny, "Edit(/"+rule+")", "Edit(/"+rule+"/**)")
		}
	}
	folders := s.opts.ReadRoots
	if s.shellScratch != nil {
		// What its commands leave in $TMPDIR, such as a screenshot, is its own.
		tmp := s.shellScratch.tmp()
		folders = append(slices.Clone(folders), tmp)
		allow = append(allow, "Edit(/"+claudeRulePath(tmp)+"/**)")
	}
	if s.opts.nativeWebEnabled() {
		tools += ",WebSearch,WebFetch"
		allow = append(allow, "WebSearch", "WebFetch")
	}
	if s.opts.MCPProxy != nil {
		allow = append(allow, "mcp__"+mcpProxyName+"__*")
	}
	private := "/" + claudeRulePath(s.private.closed)
	deny = append(deny, "Read("+private+"/**)", "Read("+private+")", "Edit("+private+"/**)", "Edit("+private+")")
	settingsObject := map[string]any{"disableAllHooks": true}
	// Commands outside the sandbox go through the app's own tool, on every
	// OS, so such a worker gets no Bash of Claude's.
	if s.opts.workerNetworkEnabled() && !s.opts.AllowOutsideWorkerCommands {
		tools += ",Bash,TaskStop" // the sandbox refuses kill for what an earlier command started
		// The sandbox is the boundary. Without this rule Claude refuses a
		// sandboxed command it isn't sure of, such as sending a form to the
		// project's own local server. Only the app runs Git.
		allow = append(allow, "Bash", "TaskStop")
		deny = append(deny, "Bash(git:*)", "Bash(gh:*)")
		protectedWrites := []string{filepath.Join(s.opts.WritableRoot, ".git"), filepath.Join(s.opts.WritableRoot, ".claude")}
		protectedWrites = append(append(protectedWrites, s.opts.GitData...), s.opts.ReadRoots...)
		filesystem := map[string]any{"denyRead": []string{s.private.closed}, "denyWrite": append(protectedWrites, s.private.closed)}
		if s.shellScratch != nil {
			filesystem["allowWrite"] = s.shellScratch.writable()
		}
		settingsObject["sandbox"] = map[string]any{
			"enabled": true, "failIfUnavailable": true, "allowUnsandboxedCommands": false,
			"autoAllowBashIfSandboxed": true,
			// A server a worker starts must be able to listen on localhost.
			"network":    map[string]any{"allowedDomains": []string{"*"}, "allowLocalBinding": true},
			"filesystem": filesystem,
		}
	}
	settingsObject["permissions"] = map[string]any{"allow": allow, "deny": deny}
	settings, err := json.Marshal(settingsObject)
	if err != nil {
		return nil, err
	}
	args := []string{"-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json"}
	s.resumed = s.opts.KeepSession && len(keptSession(s.opts.CWD)) != 0
	switch {
	case s.resumed:
		args = append(args, "--resume", claudeSessionID(s.opts.CWD))
	case s.opts.KeepSession:
		args = append(args, "--session-id", claudeSessionID(s.opts.CWD))
	default:
		args = append(args, "--no-session-persistence")
	}
	args = append(args, "--restricted", "--strict-mcp-config", "--mcp-config", s.private.mcp(),
		"--setting-sources", "", "--settings", string(settings), "--disable-slash-commands", "--no-chrome",
		"--permission-mode", "dontAsk", "--permission-prompts", "none", "--tools", tools, "--json-schema", string(schema))
	if s.opts.DeveloperInstructions != "" {
		args = append(args, "--append-system-prompt-file", s.private.instructions())
	}
	if s.opts.Model != "" {
		args = append(args, "--model", s.opts.Model)
	}
	if s.opts.Effort != "" {
		args = append(args, "--effort", s.opts.Effort)
	}
	for _, folder := range folders {
		args = append(args, "--add-dir", folder)
	}
	return args, nil
}

// claudeRulePath writes an absolute path the way Claude's Read and Edit
// rules match it: as is on Unix, and in POSIX form on Windows, where
// C:\Users\alice becomes /c/Users/alice. A leading "/" makes the rule absolute.
func claudeRulePath(path string) string {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' {
		return filepath.ToSlash(path)
	}
	return "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(path[2:])
}

func (s *claudeChannel) startLocked(schema []byte) error {
	if s.opts.workerNetworkEnabled() && s.shellScratch == nil {
		scratch, err := newTurnScratch(s.parent.temp, s.home, s.opts.Cache)
		if err != nil {
			return err
		}
		s.shellScratch = scratch
		if err := scratch.prepare(); err != nil {
			return err
		}
	}
	args, err := s.args(schema)
	if err != nil {
		return err
	}
	// Authentication stays with the operator's configured CLI. Restricted mode,
	// explicit tools and strict MCP settings do not load local project settings.
	var env []string
	for _, value := range os.Environ() {
		name, _, _ := strings.Cut(value, "=")
		if s.opts.ToolTimeout > 0 && name == "CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS" {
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
		env = append(env, value)
	}
	env = append(env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
	if s.shellScratch != nil {
		env = append(env, "CLAUDE_ENV_FILE="+claudeShellEnv(s.shellScratch))
	}
	if s.opts.ToolTimeout > 0 {
		env = append(env, "CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS=0")
	}
	if effort := s.opts.Effort; effort != "" {
		env = append(env, "CLAUDE_CODE_EFFORT_LEVEL="+effort, "CLAUDE_CODE_DISABLE_ULTRATHINK=1")
	}
	proc, err := startLineProcess(cmp.Or(s.opts.Role, "claude"), map[string]any{"provider": "claude", "session": s.opts, "args": args}, s.parent.executable, args, s.parent.requestTimeout, func(cmd *exec.Cmd) {
		cmd.Dir, cmd.Env, cmd.Stderr = s.opts.CWD, env, &s.stderr
	})
	if err != nil {
		return err
	}
	s.proc, s.schema = proc, bytes.Clone(schema)
	var class string
	proc.serve(func(stdout io.Reader) { class = s.read(stdout) }, func() { s.ended(class) })
	return nil
}

func (s *claudeChannel) Start(ctx context.Context, opts TurnOptions) (*Turn, error) {
	beforeDispatch := func(err error) (*Turn, error) { return nil, fmt.Errorf("%w: %w", ErrTurnNotDispatched, err) }
	schema, err := prepareTurn(ctx, opts)
	if err != nil {
		return nil, err
	}
	message := claudeUser(opts.Input)
	encoded, err := json.Marshal(message)
	if err != nil {
		return beforeDispatch(err)
	}
	if len(encoded) >= maxFrame {
		return beforeDispatch(errors.New("Claude input is too large"))
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return beforeDispatch(ErrDisconnected)
	}
	if s.active != nil {
		s.mu.Unlock()
		return beforeDispatch(ErrTurnActive)
	}
	// A new CLI process registers the steering hook before its first turn.
	hook := s.proc == nil
	if s.proc == nil {
		if err := s.startLocked(schema); err != nil {
			s.mu.Unlock()
			return beforeDispatch(err)
		}
	} else if !bytes.Equal(schema, s.schema) {
		s.mu.Unlock()
		return beforeDispatch(errors.New("Claude output schema changed; open a fresh channel"))
	}
	if shell := s.shellScratch; shell != nil {
		if err := errors.Join(shell.prepare(), writeClaudeShellEnv(shell)); err != nil {
			s.mu.Unlock()
			return beforeDispatch(err)
		}
	}
	r := &claudeRun{Turn: newTurn(s.shellScratch), ctx: ctx}
	r.steer = func(ctx context.Context, input string) error { return s.steerTurn(ctx, r, input) }
	r.interrupt = func(ctx context.Context) error { return s.interrupt(ctx, r) }
	s.active = r
	s.resetLocked(r)
	s.mu.Unlock()
	if hook {
		if err := s.proc.writeLine(ctx, steerHooks(rand.Text())); err != nil {
			s.disconnect(r, "Claude turn delivery could not be confirmed")
			return nil, err
		}
	}
	if err := s.proc.writeLine(ctx, message); err != nil {
		s.disconnect(r, "Claude turn delivery could not be confirmed")
		return nil, err
	}
	return r.Turn, nil
}

func claudeUser(input string) map[string]any {
	return map[string]any{"type": "user", "parent_tool_use_id": nil, "message": map[string]string{"role": "user", "content": input}}
}

func (s *claudeChannel) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.parent.requestTimeout)
	defer cancel()
	s.mu.Lock()
	s.closed = true
	active, proc := s.active, s.proc
	s.mu.Unlock()
	if active != nil {
		_ = active.stopAndWait(ctx, "Claude channel closed", func(detail string) { s.disconnect(active, detail) })
	}
	if proc != nil {
		proc.quit(ctx) // Claude Code deletes the long outputs of a session that isn't kept
		select {
		case <-proc.exited:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.parent.mu.Lock()
	delete(s.parent.channels, s)
	s.parent.mu.Unlock()
	return errors.Join(s.private.remove(), s.shellScratch.close())
}

// read consumes the CLI's stream and says why it ended.
func (s *claudeChannel) read(stdout io.Reader) string {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	for scanner.Scan() {
		var event claudeFrame
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			return "invalid-json-frame"
		}
		s.consume(event)
	}
	if scanner.Err() != nil {
		return "stdout-read-failed"
	}
	return "missing-terminal"
}

// ended runs once the CLI process is gone.
func (s *claudeChannel) ended(class string) {
	_ = s.private.remove()
	_ = s.shellScratch.close()
	if last := s.stderr.LastLine(); last != "" {
		class += ": " + last
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resumed && !s.closed && s.active != nil {
		_ = ForgetSession(s.opts.CWD) // the next one doesn't fail on it again
	}
	s.closed = true
	if s.active != nil {
		s.finishLocked(s.active, OutcomeDisconnected, "Claude stream ended without a terminal result ("+class+")")
	}
}
