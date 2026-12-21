package checks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const outputLimit = 256 << 10

type repositoryPaths struct {
	work, pointer, git, common string
	read                       []string
	readPrivate                []string
	home                       string
	npmBrokerPort              string
	npmSourceWorktree          string
}

func (e *Executor) repository(ctx context.Context, dir string) (repositoryPaths, error) {
	if !filepath.IsAbs(dir) {
		return repositoryPaths{}, errors.New("check worktree must be absolute")
	}
	work, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return repositoryPaths{}, err
	}
	pointer := filepath.Join(work, ".git")
	info, err := os.Lstat(pointer)
	if err != nil || !info.Mode().IsRegular() {
		return repositoryPaths{}, errors.New("check requires a disposable linked worktree with a regular Git pointer")
	}
	root, err := e.host(ctx, e.config.Git, "-C", work, "rev-parse", "--show-toplevel")
	if err != nil {
		return repositoryPaths{}, err
	}
	if root != work {
		return repositoryPaths{}, errors.New("check directory is not the Git worktree root")
	}
	git, err := e.host(ctx, e.config.Git, "-C", work, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return repositoryPaths{}, err
	}
	common, err := e.host(ctx, e.config.Git, "-C", work, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return repositoryPaths{}, err
	}
	git, err = filepath.EvalSymlinks(git)
	if err != nil {
		return repositoryPaths{}, err
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil {
		return repositoryPaths{}, err
	}
	if inside(work, git) || inside(work, common) || inside(git, work) || git == common || !inside(common, git) {
		return repositoryPaths{}, errors.New("check requires verified, external linked Git metadata")
	}
	return repositoryPaths{work: work, pointer: pointer, git: git, common: common}, nil
}

func runProfile(repo repositoryPaths, t tool, private []string, allowNetwork bool) ([]byte, error) {
	var p strings.Builder
	p.WriteString("default_permissions = \"agentchat\"\n[permissions.agentchat.filesystem]\n\":root\" = \"deny\"\n\":minimal\" = \"read\"\n\":slash_tmp\" = \"deny\"\n\":tmpdir\" = \"deny\"\n")
	add := func(path, grant string) error {
		if !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) {
			return errors.New("profile filesystem paths must be absolute without control characters")
		}
		fmt.Fprintf(&p, "%s = %q\n", strconv.Quote(path), grant)
		return nil
	}
	readGrants := make(map[string]bool)
	if repo.home != "" {
		if err := add(repo.home, "read"); err != nil {
			return nil, err
		}
		readGrants[repo.home] = true
	}
	for _, read := range append([]string{t.root, t.ssl}, repo.read...) {
		if read != "" && !readGrants[read] {
			readGrants[read] = true
			if inside(read, repo.work) || inside(repo.work, read) {
				return nil, errors.New("check worktree overlaps runtime grant")
			}
			if err := add(read, "read"); err != nil {
				return nil, err
			}
		}
	}
	if err := add(repo.work, "write"); err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, path := range append(append([]string{repo.pointer, repo.git, repo.common}, repo.readPrivate...), private...) {
		if seen[path] {
			continue
		}
		seen[path] = true
		if err := add(path, "deny"); err != nil {
			return nil, err
		}
	}
	fmt.Fprintf(&p, "[permissions.agentchat.network]\nenabled = %t\n", allowNetwork)
	return []byte(p.String()), nil
}

func (e *Executor) run(ctx context.Context, req Request, t tool, command, extraEnv, private []string) (result Result, runErr error) {
	result = Result{TreeID: req.TreeID, Command: req.Command}
	repo, err := e.repository(ctx, req.Worktree)
	if err != nil {
		return result, err
	}
	if err := repo.configureWorkspace(req.UseHomeFolder, req.WarmReadRoots); err != nil {
		return result, err
	}
	if err := e.addCompositeReadRoots(ctx, &repo, req.CompositeReadRoots); err != nil {
		return result, err
	}
	e.mu.Lock()
	if e.active[repo.work] {
		e.mu.Unlock()
		return result, errors.New("check worktree already has an active launcher")
	}
	e.active[repo.work] = true
	e.mu.Unlock()
	defer func() { e.mu.Lock(); delete(e.active, repo.work); e.mu.Unlock() }()
	if req.Warm {
		return e.launch(ctx, req, result, repo, t, command, extraEnv, private)
	}
	recipe, manifestName := "go-mod-download", "go.mod"
	if req.Toolchain == ToolchainNode {
		recipe, manifestName = "npm-ci", "package.json"
	}
	if _, err := os.Lstat(filepath.Join(repo.work, manifestName)); errors.Is(err, os.ErrNotExist) {
		return e.launch(ctx, req, result, repo, t, command, extraEnv, private)
	} else if err != nil {
		return result, err
	}
	stage, err := os.MkdirTemp(repo.work, ".agentchat-prepare-")
	if err != nil {
		return result, err
	}
	defer func() {
		if err := removePreparation(stage); err != nil {
			result.Passed = false
			runErr = errors.Join(runErr, fmt.Errorf("remove private preparation stage: %w", err))
		}
	}()
	prepared, err := e.prepareStage(ctx, repo, t, PrepareRequest{Worktree: repo.work, Recipe: recipe, Timeout: req.Timeout}, stage)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrDependencyPreparation, err)
	}
	if !prepared.Passed {
		prepared.TreeID = req.TreeID
		prepared.Command = req.Command
		prepared.Stderr = "offline check preparation failed: " + prepared.Stderr
		return prepared, nil
	}
	if req.Toolchain == ToolchainGo {
		extraEnv = append(extraEnv, "GOMODCACHE="+filepath.Join(stage, "modules"), "GOFLAGS=-modcacherw")
	} else {
		modules := filepath.Join(repo.work, "node_modules")
		if _, err := os.Lstat(modules); !errors.Is(err, os.ErrNotExist) {
			return result, errors.New("check worktree has pre-existing node_modules")
		}
		preparedModules := filepath.Join(stage, "node_modules")
		if owned, err := os.Lstat(preparedModules); err == nil {
			if !owned.IsDir() {
				return result, errors.New("prepared node_modules is not a directory")
			}
			if err := os.Rename(preparedModules, modules); err != nil {
				return result, err
			}
			defer cleanupCheckDirectory(modules, owned, &result, &runErr)
		} else if !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
	}
	return e.launch(ctx, req, result, repo, t, command, extraEnv, private)
}

func (e *Executor) launch(ctx context.Context, req Request, result Result, repo repositoryPaths, t tool, command, extraEnv, private []string) (final Result, runErr error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	config, err := os.MkdirTemp(e.config.DataDir, "launcher-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(config)
	profile, err := runProfile(repo, t, append(private, config), req.AllowNetwork)
	if err != nil {
		return result, err
	}
	if err := os.WriteFile(filepath.Join(config, "config.toml"), profile, 0600); err != nil {
		return result, err
	}
	scratch, err := os.MkdirTemp(repo.work, ".agentchat-check-")
	if err != nil {
		return result, err
	}
	owned, err := os.Lstat(scratch)
	if err != nil {
		return result, fmt.Errorf("identify private check scratch: %w", err)
	}
	defer cleanupCheckDirectory(scratch, owned, &final, &runErr)
	for _, dir := range []string{"home", "tmp", "cache", "modules"} {
		if err := os.Mkdir(filepath.Join(scratch, dir), 0700); err != nil {
			return result, err
		}
	}
	for _, file := range []string{"npmrc", "global-npmrc"} {
		if err := os.WriteFile(filepath.Join(scratch, file), nil, 0600); err != nil {
			return result, err
		}
	}
	launcherTmp := filepath.Join(config, "tmp")
	if err := os.Mkdir(launcherTmp, 0700); err != nil {
		return result, err
	}
	goProxy, goSumDB, npmOffline := "off", "off", "true"
	if req.AllowNetwork {
		goProxy, goSumDB, npmOffline = "https://proxy.golang.org,direct", "sum.golang.org", "false"
	}
	home := filepath.Join(scratch, "home")
	if repo.home != "" {
		home = repo.home
	}
	childEnv := []string{
		"PATH=" + filepath.Dir(t.binary) + ":/usr/bin:/bin",
		"HOME=" + home, "TMPDIR=" + filepath.Join(scratch, "tmp"),
		"XDG_CACHE_HOME=" + filepath.Join(scratch, "cache"), "XDG_CONFIG_HOME=" + filepath.Join(scratch, "home"),
		"GOCACHE=" + filepath.Join(scratch, "cache"), "GOMODCACHE=" + filepath.Join(scratch, "modules"),
		"GOPROXY=" + goProxy, "GOSUMDB=" + goSumDB, "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off",
		"npm_config_offline=" + npmOffline, "npm_config_audit=false", "npm_config_fund=false", "npm_config_update_notifier=false",
		"npm_config_userconfig=" + filepath.Join(scratch, "npmrc"),
		"npm_config_globalconfig=" + filepath.Join(scratch, "global-npmrc"),
		"npm_config_cache=" + filepath.Join(scratch, "cache"),
	}
	// Go telemetry can spawn a new session outside the check process group.
	// Set the mode in this invocation's private HOME before any Go operation.
	if t.manager == "" && repo.home == "" {
		command = append([]string{"/bin/sh", "-c", `"$1" telemetry off || exit; shift; exec "$@"`, "agentchat-go-check", t.binary}, command...)
	}
	launcher := e.config.Codex
	args := []string{"sandbox", "-P", "agentchat", "-C", repo.work, "--", "/usr/bin/env", "-i"}
	environment := []string{"PATH=/usr/bin:/bin", "CODEX_HOME=" + config, "HOME=" + config, "TMPDIR=" + launcherTmp}
	if repo.npmBrokerPort != "" {
		launcher = "/usr/bin/sandbox-exec"
		args = []string{"-p", npmMetadataProfile(repo, e.config.DataDir, t)}
		environment = append(childEnv, extraEnv...)
	} else {
		args = append(args, childEnv...)
		args = append(args, extraEnv...)
	}
	args = append(args, command...)
	cmd := exec.Command(launcher, args...)
	cmd.Dir = repo.work
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := createDescriptor(scratch, "stdin")
	if err != nil {
		return result, err
	}
	defer stdin.Close()
	stdout, err := createDescriptor(scratch, "stdout")
	if err != nil {
		return result, err
	}
	defer stdout.Close()
	stderr, err := createDescriptor(scratch, "stderr")
	if err != nil {
		return result, err
	}
	defer stderr.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	started := time.Now()
	deadline, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("launch check sandbox: %w", err)
	}
	state := waitCheck(deadline, cmd, stdout, stderr)
	result.Duration = time.Since(started)
	result.TimedOut = state.timedOut
	result.Cancelled = state.cancelled
	result.OutputLimited = state.outputLimited
	if cmd.ProcessState != nil {
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			result.Signal = status.Signal().String()
		} else {
			code := cmd.ProcessState.ExitCode()
			result.ExitCode = &code
		}
	}
	redact := strings.NewReplacer(config, "<launcher>", scratch, "<check scratch>", repo.common, "<git metadata>", repo.work, "<worktree>")
	result.Stdout = redact.Replace(readOutput(stdout))
	result.Stderr = redact.Replace(readOutput(stderr))
	result.Passed = state.err == nil && !result.TimedOut && !result.Cancelled && !result.OutputLimited
	if state.err != nil {
		var exit *exec.ExitError
		if !errors.As(state.err, &exit) {
			return result, state.err
		}
	}
	return result, nil
}

func createDescriptor(dir, name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
}

type waitResult struct {
	err                                error
	timedOut, cancelled, outputLimited bool
}

func readOutput(file *os.File) string {
	_, _ = file.Seek(0, io.SeekStart)
	bytes, _ := io.ReadAll(io.LimitReader(file, outputLimit))
	return strings.ToValidUTF8(string(bytes), "�")
}

func (repo *repositoryPaths) configureWorkspace(useHome bool, warmRoots []string) error {
	if useHome {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return errors.New("operator home is unavailable")
		}
		home, err = filepath.EvalSymlinks(home)
		if err != nil || home == string(filepath.Separator) || inside(repo.work, home) {
			return errors.New("operator home overlaps the check checkout or is unavailable")
		}
		if info, err := os.Stat(home); err != nil || !info.IsDir() {
			return errors.New("operator home is unavailable")
		}
		repo.home = home
	}
	for _, path := range warmRoots {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !filepath.IsAbs(path) || real != path || inside(real, repo.work) || inside(repo.work, real) ||
			inside(real, repo.common) || inside(repo.common, real) {
			return errors.New("warm folder must be a canonical directory outside the checkout and Git metadata")
		}
		if info, err := os.Stat(real); err != nil || !info.IsDir() {
			return errors.New("warm folder is unavailable")
		}
		repo.read = append(repo.read, real)
	}
	return nil
}

func (e *Executor) addCompositeReadRoots(ctx context.Context, repo *repositoryPaths, paths []string) error {
	for _, path := range paths {
		sibling, err := e.repository(ctx, path)
		if err != nil || sibling.work != path || inside(repo.work, path) || inside(path, repo.work) || sibling.common == repo.common {
			return errors.New("composite check read root is not a verified sibling worktree")
		}
		repo.read = append(repo.read, path)
		repo.readPrivate = append(repo.readPrivate, sibling.pointer, sibling.git, sibling.common)
	}
	return nil
}
