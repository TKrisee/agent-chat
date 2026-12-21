package checks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Toolchain string

const (
	ToolchainGo   Toolchain = "go"
	ToolchainNode Toolchain = "node"
	minimumCodex            = "0.177.1"
)

type Config struct {
	Codex, Git, Go, Node, NPM, DataDir string
}

type Request struct {
	ChecksOutsideSandbox      bool
	OutsidePrepare            string
	OutsideAuthorization      func(context.Context) error
	OutsideVerify             func(context.Context) error
	Worktree, TreeID, Command string
	Toolchain                 Toolchain
	Timeout                   time.Duration
	AllowNetwork              bool
	UseHomeFolder             bool
	WarmReadRoots             []string
	CompositeReadRoots        []string
	// Warm checks use the project-owned reusable checkout as supplied, with
	// no automatic manifest preparation or dependency directory cleanup.
	Warm bool
}

// ErrDependencyPreparation identifies failures before the check command ran.
var ErrDependencyPreparation = errors.New("check dependency preparation failed")

type PrepareRequest struct {
	Worktree, Recipe   string
	Timeout            time.Duration
	WarmReadRoots      []string
	CompositeReadRoots []string
}

type Result struct {
	OutsideSandbox                             bool
	TreeID, Command                            string
	Passed, TimedOut, Cancelled, OutputLimited bool
	ExitCode                                   *int
	Signal                                     string
	Duration                                   time.Duration
	Stdout, Stderr                             string
}

type Executor struct {
	config           Config
	benchmarkTimings bool
	mu               sync.Mutex
	verified         map[Toolchain]toolIdentity
	active           map[string]bool
}

type tool struct {
	binary, manager, root, ssl string
}

type toolIdentity struct {
	signature string
	info      tool
}

func New(config Config) (*Executor, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("the checks profile has only been verified on macOS")
	}
	if !filepath.IsAbs(config.DataDir) {
		return nil, errors.New("checks data directory must be absolute")
	}
	if err := os.MkdirAll(config.DataDir, 0700); err != nil {
		return nil, err
	}
	data, err := filepath.EvalSymlinks(config.DataDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(data)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("checks data directory must be private")
	}
	config.DataDir = data
	config.Codex, err = codexLauncher(config.Codex)
	if err != nil {
		return nil, fmt.Errorf("Codex sandbox launcher: %w", err)
	}
	config.Git, err = executable(config.Git, "git")
	if err != nil {
		return nil, fmt.Errorf("Git metadata resolver: %w", err)
	}
	return &Executor{config: config, benchmarkTimings: os.Getenv("AGENTCHAT_BENCHMARK_TIMINGS") == "1", verified: make(map[Toolchain]toolIdentity), active: make(map[string]bool)}, nil
}

func codexLauncher(path string) (string, error) {
	resolved, err := executable(path, "codex")
	if err != nil {
		return "", err
	}
	if filepath.Base(resolved) != "codex.js" {
		return resolved, nil
	}
	// The npm installation exposes a Node shim on PATH. Use its bundled
	// native launcher so the isolated launcher's environment needs no Node.
	packageRoot := filepath.Dir(filepath.Dir(resolved))
	arch, triple := "arm64", "aarch64-apple-darwin"
	if runtime.GOARCH == "amd64" {
		arch, triple = "x64", "x86_64-apple-darwin"
	}
	for _, root := range []string{
		filepath.Join(packageRoot, "node_modules", "@openai", "codex-darwin-"+arch, "vendor"),
		filepath.Join(filepath.Dir(packageRoot), "codex-darwin-"+arch, "vendor"),
		filepath.Join(packageRoot, "vendor"),
	} {
		binary, err := executable(filepath.Join(root, triple, "bin", "codex"), "")
		if err == nil {
			return binary, nil
		}
	}
	return "", errors.New("Codex npm shim is missing its bundled native launcher")
}

func executable(path, fallback string) (string, error) {
	if path == "" {
		path = fallback
	}
	path, err := exec.LookPath(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func (e *Executor) discover(ctx context.Context, chain Toolchain) (toolIdentity, error) {
	var t tool
	var err error
	switch chain {
	case ToolchainGo:
		t.binary, err = executable(e.config.Go, "go")
	case ToolchainNode:
		t.binary, err = executable(e.config.Node, "node")
	default:
		return toolIdentity{}, fmt.Errorf("unsupported check toolchain %q", chain)
	}
	if err != nil {
		return toolIdentity{}, err
	}
	t.root = filepath.Dir(filepath.Dir(t.binary))
	if t.root == "/" || t.root == "/usr" || t.root == "/usr/local" || t.root == "/opt/homebrew" {
		return toolIdentity{}, errors.New("toolchain executable does not identify a narrow installation root")
	}
	if chain == ToolchainGo {
		if info, err := os.Stat(filepath.Join(t.root, "src", "runtime")); err != nil || !info.IsDir() {
			return toolIdentity{}, errors.New("Go installation has no standard-library source at the resolved root")
		}
	} else {
		manager := e.config.NPM
		if manager == "" {
			manager = filepath.Join(t.root, "lib", "node_modules", "npm", "bin", "npm-cli.js")
		}
		t.manager, err = filepath.EvalSymlinks(manager)
		if err != nil {
			return toolIdentity{}, fmt.Errorf("npm CLI: %w", err)
		}
		if !inside(t.root, t.manager) {
			return toolIdentity{}, errors.New("npm CLI is outside the resolved Node installation")
		}
		const ssl = "/System/Library/OpenSSL/openssl.cnf"
		t.ssl, err = filepath.EvalSymlinks(ssl)
		if err != nil || t.ssl != ssl {
			return toolIdentity{}, errors.New("missing or redirected system OpenSSL configuration")
		}
	}
	var version string
	if chain == ToolchainGo {
		version, err = e.goVersion(ctx, t.binary)
	} else {
		version, err = e.host(ctx, t.binary, "--version")
	}
	if err != nil {
		return toolIdentity{}, err
	}
	codex, err := e.host(ctx, e.config.Codex, "--version")
	if err != nil {
		return toolIdentity{}, err
	}
	if !supportedLauncherVersion(codex) {
		return toolIdentity{}, fmt.Errorf("Codex launcher %s or newer is required, found %q", minimumCodex, codex)
	}
	signature := []string{version, codex}
	for _, path := range []string{e.config.Codex, e.config.Git, t.binary, t.manager, t.ssl} {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return toolIdentity{}, err
		}
		signature = append(signature, fmt.Sprintf("%s:%d:%s", path, info.Size(), info.ModTime()))
	}
	return toolIdentity{signature: strings.Join(signature, "\n"), info: t}, nil
}

var launcherVersionPattern = regexp.MustCompile(`^codex-cli ([0-9]+)\.([0-9]+)\.([0-9]+)$`)

func supportedLauncherVersion(version string) bool {
	matched := launcherVersionPattern.FindStringSubmatch(version)
	if len(matched) != 4 {
		return false
	}
	for i, minimum := range []int{0, 177, 1} {
		candidate, err := strconv.Atoi(matched[i+1])
		if err != nil {
			return false
		}
		if candidate != minimum {
			return candidate > minimum
		}
	}
	return true
}

func inside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (e *Executor) host(ctx context.Context, program string, args ...string) (string, error) {
	return e.hostWithHome(ctx, e.config.DataDir, program, args...)
}

// A plain go version can start the telemetry sidecar on a fresh home.
// Disable telemetry via the supported command before inspecting Go.
func (e *Executor) goVersion(ctx context.Context, binary string) (string, error) {
	home, err := os.MkdirTemp(e.config.DataDir, "go-version-")
	if err != nil {
		return "", err
	}
	version, runErr := func() (string, error) {
		if _, err := e.hostWithHome(ctx, home, binary, "telemetry", "off"); err != nil {
			return "", fmt.Errorf("disable Go telemetry in private probe home: %w", err)
		}
		return e.hostWithHome(ctx, home, binary, "version")
	}()
	return version, errors.Join(runErr, os.RemoveAll(home))
}

func (e *Executor) hostWithHome(ctx context.Context, home, program string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GOENV=off", "GOTOOLCHAIN=local"}
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", filepath.Base(program), strings.Join(args, " "), err)
	}
	return strings.TrimSuffix(string(output), "\n"), nil
}

func (e *Executor) verifiedTool(ctx context.Context, chain Toolchain) (tool, error) {
	e.mu.Lock()
	identity, ok := e.verified[chain]
	e.mu.Unlock()
	if !ok {
		return tool{}, fmt.Errorf("%s check startup probe has not passed", chain)
	}
	current, err := e.discover(ctx, chain)
	if err != nil {
		return tool{}, err
	}
	if current.signature != identity.signature {
		return tool{}, fmt.Errorf("%s launcher or toolchain changed; rerun the startup probe", chain)
	}
	return identity.info, nil
}

// WarmLinksVerified reports whether an installed check profile has passed
// the read-only warm target probe.
func (e *Executor) WarmLinksVerified() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.verified) > 0
}

func (e *Executor) Run(ctx context.Context, req Request) (Result, error) {
	if req.Timeout <= 0 || strings.TrimSpace(req.Command) == "" || len(req.Command) > 128<<10 || strings.ContainsRune(req.Command, 0) || req.TreeID == "" {
		return Result{}, errors.New("check requires a tree ID, a bounded command and a positive timeout")
	}
	if e.benchmarkTimings && (req.Toolchain == ToolchainGo || req.Toolchain == ToolchainNode) {
		defer logBenchmarkTiming("check", string(req.Toolchain), time.Now())
	}
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	if req.ChecksOutsideSandbox {
		return e.runOutside(ctx, req)
	}
	t, err := e.verifiedTool(ctx, req.Toolchain)
	if err != nil {
		return Result{}, err
	}
	return e.run(ctx, req, t, []string{"/bin/sh", "-c", req.Command}, nil, nil)
}

// listenProbe creates a real local listener and proves the same client can
// connect before running its sandboxed counterpart.
func listenProbe(ctx context.Context, e *Executor) (net.Listener, string, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	if _, err := e.host(ctx, "/usr/bin/nc", "-z", "-w", "2", "127.0.0.1", port); err != nil {
		_ = ln.Close()
		return nil, "", fmt.Errorf("loopback control failed: %w", err)
	}
	return ln, port, nil
}

func logBenchmarkTiming(stage, reason string, started time.Time) {
	fmt.Fprintf(os.Stderr, "agentchat-benchmark stage=%s reason=%s elapsed_ms=%d\n", stage, reason, time.Since(started).Milliseconds())
}
