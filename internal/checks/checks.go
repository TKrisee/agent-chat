// Package checks runs a part's check command and a worker's commands outside
// the sandbox. A sandboxed run goes through
// `codex sandbox` with a permission profile written for that run. A run
// outside the sandbox can write only its own folders (package fence), and so
// can every run on Windows.
package checks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TKrisee/agent-chat/internal/checkscratch"
	"github.com/TKrisee/agent-chat/internal/fence"
	"github.com/TKrisee/agent-chat/internal/platform"
	"github.com/TKrisee/agent-chat/internal/shell"
)

// MaxWorkerCommand is the longest a worker's command may run.
const MaxWorkerCommand = 10 * time.Minute

// outputLimit is how much of the end of each output stream a result keeps.
const outputLimit = 256 << 10

type Config struct {
	// DataDir holds each run's scratch folder while it runs. New empties it.
	DataDir string
	// TempOwner names the runs' TMPDIRs (checkscratch.Owner).
	TempOwner string
	// Programs is the folder with the programs the app installed, which every
	// run can read.
	Programs string
}

type Request struct {
	// TreeID is the commit the worktree is at.
	Worktree, TreeID, Command string
	// Cache is the folder of package caches the project's workers and checks
	// share. Empty keeps them in the run's scratch folder.
	Cache         string
	Timeout       time.Duration
	UseHomeFolder bool
	// Reads are folders the check can read but not change: the project's other
	// folders, and where Git keeps its data for all of them.
	Reads                []string
	ChecksOutsideSandbox bool
	// OutsideAuthorization confirms, just before the command starts, that the
	// project still allows running outside the sandbox.
	OutsideAuthorization func(context.Context) error
	// TurnHome and TurnTemp are the private home and the TMPDIR of the turn a
	// worker command belongs to, which its next commands see too.
	TurnHome, TurnTemp string
}

type Result struct {
	OutsideSandbox              bool
	TreeID, Command             string
	Passed, TimedOut, Cancelled bool
	// OutputLimited means earlier output was discarded; the exit status is unaffected.
	OutputLimited  bool
	ExitCode       *int
	Signal         string
	Duration       time.Duration
	Stdout, Stderr string
}

type Executor struct {
	codex, dataDir, temp, programs string
}

func New(config Config) (*Executor, error) {
	if !filepath.IsAbs(config.DataDir) {
		return nil, errors.New("checks data directory must be absolute")
	}
	// A scratch folder still there belongs to a run a crash ended.
	if err := checkscratch.RemoveAll(config.DataDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(config.DataDir, 0o700); err != nil {
		return nil, err
	}
	data, err := filepath.EvalSymlinks(config.DataDir)
	if err != nil {
		return nil, err
	}
	codex, err := exec.LookPath("codex")
	if err != nil {
		return nil, fmt.Errorf("checks run in Codex's sandbox: %w", err)
	}
	if _, err := shell.Argv(""); err != nil {
		return nil, fmt.Errorf("checks run with a POSIX shell: %w", err)
	}
	return &Executor{codex: codex, dataDir: data, temp: config.TempOwner, programs: config.Programs}, nil
}

// Run runs a planned check in a worker's folder: in the sandbox, or on the
// host when the project allows running outside the sandbox.
func (e *Executor) Run(ctx context.Context, req Request) (Result, error) {
	if req.TreeID == "" {
		return Result{}, errors.New("a check runs only on committed files")
	}
	argv, err := shell.Argv(req.Command)
	if err != nil {
		return Result{}, err
	}
	run := launch{dir: req.Worktree, argv: argv, useHome: req.UseHomeFolder, cache: req.Cache}
	if req.ChecksOutsideSandbox {
		if req.OutsideAuthorization == nil {
			return Result{}, errors.New("a check outside the sandbox needs the project's approval")
		}
		run.authorize = req.OutsideAuthorization
	} else {
		run.sandbox = &sandbox{reads: append([]string{argv[0], e.programs}, req.Reads...)}
	}
	return e.launch(ctx, req.Timeout, req.Command, req.TreeID, run)
}

// RunWorkerCommand runs a worker's shell command outside the sandbox in its
// own copy, for a project that allows it.
func (e *Executor) RunWorkerCommand(ctx context.Context, req Request) (Result, error) {
	if !req.ChecksOutsideSandbox || req.OutsideAuthorization == nil || req.TreeID != "" || req.Timeout > MaxWorkerCommand {
		return Result{}, fmt.Errorf("a command outside the sandbox needs an approved worker and at most %v", MaxWorkerCommand)
	}
	argv, err := shell.Argv(req.Command)
	if err != nil {
		return Result{}, err
	}
	run := launch{dir: req.Worktree, argv: argv, useHome: req.UseHomeFolder, cache: req.Cache,
		home: req.TurnHome, temp: req.TurnTemp, authorize: req.OutsideAuthorization}
	return e.launch(ctx, req.Timeout, req.Command, "", run)
}

type launch struct {
	dir     string
	argv    []string
	useHome bool
	cache   string
	// home and temp are a turn's own folders. Empty makes new ones.
	home, temp string
	// sandbox is nil for a run outside the sandbox.
	sandbox *sandbox
	// authorize confirms a run outside the sandbox just before it starts.
	authorize func(context.Context) error
}

// launch runs one command with its own scratch folder and TMPDIR, and
// removes both afterwards, unless they are the turn's. The package caches
// outlive the run when the request names the project's cache folder.
// Whatever the command leaves running ends with it.
func (e *Executor) launch(ctx context.Context, timeout time.Duration, command, treeID string, run launch) (result Result, err error) {
	result = Result{TreeID: treeID, Command: command}
	if timeout <= 0 || strings.TrimSpace(command) == "" || len(command) > 128<<10 || strings.ContainsRune(command, 0) {
		return result, errors.New("a check needs a bounded command and a positive timeout")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := fence.Folder(run.dir)
	if err != nil {
		return result, err
	}
	scratch, err := os.MkdirTemp(e.dataDir, "run-")
	if err != nil {
		return result, err
	}
	defer func() {
		// A program that left the command's group can still be writing here.
		// The next start clears what stays.
		if err := checkscratch.RemoveAll(scratch); err != nil {
			slog.Warn("a command's scratch folder stayed", "error", err)
		}
	}()
	temp := run.temp
	if temp == "" {
		own, err := checkscratch.NewTemp(e.temp)
		if err != nil {
			return result, err
		}
		defer own.Close()
		temp = own.Path
	}
	home := cmp.Or(run.home, filepath.Join(scratch, "home"))
	if run.useHome {
		if home, err = operatorHome(); err != nil {
			return result, err
		}
	} else if err := os.MkdirAll(home, 0o700); err != nil {
		return result, err
	}
	cache := cmp.Or(run.cache, filepath.Join(scratch, "cache"))
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return result, err
	}
	if cache, err = fence.Folder(cache); err != nil {
		return result, err
	}
	env, err := environment(home, cache, temp)
	if err != nil {
		return result, err
	}
	// Of the operator's home folder a run can write only the caches.
	writes := []string{dir, scratch, temp, cache}
	if !run.useHome {
		writes = append(writes, home)
	}
	argv := run.argv
	// On Windows Codex's sandbox can't close a folder to reads without an
	// administrator's setup, so there a sandboxed run gets the fence instead.
	sandboxed := run.sandbox != nil && runtime.GOOS != "windows"
	if sandboxed {
		codexHome := filepath.Join(scratch, "codex")
		if err := os.Mkdir(codexHome, 0o700); err != nil {
			return result, err
		}
		profile, err := run.sandbox.profile(writes, codexHome, run.useHome)
		if err != nil {
			return result, err
		}
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), profile, 0o600); err != nil {
			return result, err
		}
		argv = append([]string{e.codex, "sandbox", "-P", "agentchat", "-C", dir, "--"}, argv...)
		env = append(env, "CODEX_HOME="+codexHome)
	}
	if run.authorize != nil {
		if err := run.authorize(ctx); err != nil {
			return result, err
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	group := platform.NewGroup(cmd)
	cmd.Cancel = group.End
	if !sandboxed {
		// Programs of the operator's, such as a game engine's editor, fail
		// when they can't keep their caches. Windows has no folder that is
		// for caches alone.
		if caches, err := os.UserCacheDir(); err == nil && runtime.GOOS != "windows" {
			if caches, err = fence.Folder(caches); err == nil {
				writes = append(writes, caches)
			}
		}
		if err := fence.Apply(cmd, writes...); err != nil {
			return result, err
		}
	}
	cmd.WaitDelay = time.Second
	stdout, stderr := platform.Tail{Limit: outputLimit}, platform.Tail{Limit: outputLimit}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	started := time.Now()
	if err := group.Start(); err != nil {
		return result, fmt.Errorf("start the command: %w", err)
	}
	result.OutsideSandbox = run.sandbox == nil
	waitErr := cmd.Wait()
	_ = group.End()
	result.Duration = time.Since(started)
	defer func() {
		slog.Debug("command", "command", command, "folder", dir, "took", result.Duration.Round(time.Millisecond), "passed", result.Passed, "timed out", result.TimedOut)
	}()
	result.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	result.Cancelled = errors.Is(ctx.Err(), context.Canceled)
	out, outCut := stdout.Text()
	errOut, errCut := stderr.Text()
	result.OutputLimited = outCut || errCut
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		result.Signal = status.Signal().String()
	} else {
		code := cmd.ProcessState.ExitCode()
		result.ExitCode = &code
	}
	names := []string{scratch, "<check scratch>", dir, "<worktree>"}
	if run.temp == "" {
		names = append(names, temp, "<check temp>")
	}
	redact := strings.NewReplacer(names...)
	result.Stdout, result.Stderr = redact.Replace(out), redact.Replace(errOut)
	result.Passed = ctx.Err() == nil && cmd.ProcessState.Success()
	var exit *exec.ExitError
	// A helper process that keeps the output open past the command's exit
	// (exec.ErrWaitDelay) doesn't change the command's own result.
	if waitErr != nil && ctx.Err() == nil && !errors.As(waitErr, &exit) && !errors.Is(waitErr, exec.ErrWaitDelay) {
		return result, waitErr
	}
	return result, nil
}

// environment is what a run sees: its own home (unless the project uses the
// operator's), its own TMPDIR, and the operator's PATH and locale. Nothing
// else from the app's environment is passed on.
func environment(home, cache, temp string) ([]string, error) {
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		// A relative entry would resolve inside the project's copy.
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	env := []string{
		"HOME=" + home, "USERPROFILE=" + home, "TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp,
		"PATH=" + strings.Join(path, string(os.PathListSeparator)),
		// A Git prompt would hang an unattended run, so Git fails instead.
		"GIT_TERMINAL_PROMPT=0",
		// .NET would build in servers it shares with builds outside this run.
		"UseSharedCompilation=false", "MSBUILDDISABLENODEREUSE=1",
	}
	for name, value := range checkscratch.Env(cache) {
		env = append(env, name+"="+value)
	}
	for _, name := range []string{"LANG", "LC_ALL", "LC_CTYPE", "TZ", "TERM",
		"SystemRoot", "ComSpec", "PATHEXT", "OS", "SystemDrive", "ProgramData", "ProgramFiles", "ProgramFiles(x86)"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if runtime.GOOS == "windows" {
		// Programs there look up these folders of the home by name.
		for name, folder := range map[string]string{"APPDATA": "Roaming", "LOCALAPPDATA": "Local"} {
			folder = filepath.Join(home, "AppData", folder)
			if err := os.MkdirAll(folder, 0o700); err != nil {
				return nil, err
			}
			env = append(env, name+"="+folder)
		}
	}
	return env, nil
}

func operatorHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || home == filepath.Dir(home) {
		return "", errors.New("the operator's home folder is unavailable")
	}
	return home, nil
}

type sandbox struct{ reads []string }

// profile is the run's Codex permission profile. A sandboxed run can read
// the computer, apart from the home folder when the project doesn't use it,
// and writes only its own folders. /tmp is readable because the run's TMPDIR
// is in there: Node resolves a script's path folder by folder.
func (s *sandbox) profile(writes []string, codexHome string, useHome bool) ([]byte, error) {
	home, err := operatorHome()
	if err != nil {
		return nil, err
	}
	grants := map[string]string{}
	for _, read := range s.reads {
		read, err := filepath.EvalSymlinks(read)
		if err != nil {
			return nil, err
		}
		grants[read] = "read"
	}
	for _, write := range writes {
		grants[write] = "write"
	}
	grants[codexHome] = "deny"
	if !useHome {
		for _, root := range toolRoots(home) {
			grants[root] = "read"
		}
		if err := closeHome(grants, home); err != nil {
			return nil, err
		}
	}
	var p strings.Builder
	p.WriteString("default_permissions = \"agentchat\"\n\n[permissions.agentchat.filesystem]\n\":root\" = \"read\"\n\":slash_tmp\" = \"read\"\n")
	for _, path := range slices.Sorted(maps.Keys(grants)) {
		fmt.Fprintf(&p, "%s = %q\n", strconv.Quote(path), grants[path])
	}
	p.WriteString("\n[permissions.agentchat.network]\nenabled = true\n")
	return []byte(p.String()), nil
}

// closeHome denies everything in the home folder except the paths the run
// is granted. The folders on the way to them stay open, because tools
// resolve a path one folder at a time; their other entries are denied.
func closeHome(grants map[string]string, home string) error {
	var open []string
	for path := range grants {
		if path != home && platform.Inside(home, path) {
			open = append(open, path)
		}
	}
	var walk func(string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if _, granted := grants[path]; granted {
				continue
			}
			if slices.ContainsFunc(open, func(granted string) bool { return platform.Inside(path, granted) }) {
				if err := walk(path); err != nil {
					return err
				}
				continue
			}
			grants[path] = "deny"
		}
		return nil
	}
	return walk(home)
}

// toolRoots are the folders inside home that PATH runs programs from, such
// as nvm's Node or a Go SDK. A bin folder brings its parent, which holds the
// tool's libraries; the home folder itself never opens this way.
func toolRoots(home string) []string {
	var roots []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil || dir == home || !platform.Inside(home, dir) {
			continue
		}
		if parent := filepath.Dir(dir); filepath.Base(dir) == "bin" && parent != home {
			dir = parent
		}
		roots = append(roots, dir)
	}
	return roots
}
