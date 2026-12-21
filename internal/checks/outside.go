package checks

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Ordinary checks remain sandboxed. The host runner serves only an owned,
// explicitly checked snapshot and never runs preparation or changes an index.
func (e *Executor) runOutside(ctx context.Context, req Request) (result Result, runErr error) {
	result = Result{TreeID: req.TreeID, Command: req.Command}
	if runtime.GOOS != "darwin" {
		return result, errors.New("checks outside the sandbox are not supervised on this platform")
	}
	if !req.Warm || req.OutsideAuthorization == nil || req.OutsideVerify == nil {
		return result, errors.New("outside check requires the planned command, an owned snapshot and current project approval")
	}
	if len(req.WarmReadRoots) != 0 {
		return result, errors.New("checks outside the sandbox cannot use shared warm links; choose private copies")
	}
	repo, err := e.repository(ctx, req.Worktree)
	if err != nil {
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
	roots := append([]string{repo.work}, req.CompositeReadRoots...)
	stamp, err := e.outsideMetadataStamp(ctx, roots)
	if err != nil {
		return result, err
	}
	verify := func(verifyCtx context.Context) error {
		current, err := e.outsideMetadataStamp(verifyCtx, roots)
		if err != nil {
			return err
		}
		if stamp != current {
			return errors.New("outside check changed its Git metadata")
		}

		if err := req.OutsideVerify(verifyCtx); err != nil {
			return err
		}
		return e.verifyOutsideTrees(verifyCtx, roots)
	}
	if err := verify(ctx); err != nil {
		return result, err
	}
	env, err := outsideEnvironment()
	if err != nil {
		return result, err
	}
	if req.OutsidePrepare != "" {
		hydration, err := e.prepareOutsideDependencies(ctx, repo, req)
		if hydration.cleanup != nil {
			defer hydration.cleanup(&result, &runErr)
		}
		if err != nil {
			return result, err
		}
		env = append(env, hydration.env...)
		if err := verify(ctx); err != nil {
			return result, err
		}
	}
	scratch, err := os.MkdirTemp(repo.work, ".agentchat-check-")
	if err != nil {
		return result, err
	}
	owned, err := os.Lstat(scratch)
	if err != nil {
		return result, err
	}
	defer cleanupCheckDirectory(scratch, owned, &result, &runErr)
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
	cmd := exec.Command("/bin/sh", "-c", req.Command)
	cmd.Dir, cmd.Env = repo.work, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := req.OutsideAuthorization(ctx); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("launch planned check: %w", err)
	}
	result.OutsideSandbox = true
	state := waitCheck(ctx, cmd, stdout, stderr)
	result.Duration = time.Since(started)
	result.TimedOut, result.Cancelled, result.OutputLimited = state.timedOut, state.cancelled, state.outputLimited
	if cmd.ProcessState != nil {
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			result.Signal = status.Signal().String()
		} else {
			code := cmd.ProcessState.ExitCode()
			result.ExitCode = &code
		}
	}
	redact := strings.NewReplacer(scratch, "<check scratch>", repo.common, "<git metadata>", repo.work, "<worktree>")
	result.Stdout, result.Stderr = redact.Replace(readOutput(stdout)), redact.Replace(readOutput(stderr))
	result.Passed = state.err == nil && !result.TimedOut && !result.Cancelled && !result.OutputLimited
	if result.Passed {
		verifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		verifyErr := verify(verifyCtx)
		cancel()
		if verifyErr != nil {
			result.Passed = false
			return result, verifyErr
		}
	}
	if state.err != nil {
		var exit *exec.ExitError
		if !errors.As(state.err, &exit) {
			return result, state.err
		}
	}
	return result, nil
}

func outsideEnvironment() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return nil, errors.New("the operator home folder is unavailable")
	}
	temp := os.TempDir()
	if !filepath.IsAbs(temp) {
		return nil, errors.New("the operator temporary directory is unavailable")
	}
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	path = append(path, "/usr/bin", "/bin")
	env := []string{"HOME=" + home, "TMPDIR=" + temp, "PATH=" + strings.Join(path, string(os.PathListSeparator))}
	for _, name := range []string{"LANG", "LC_ALL", "LC_CTYPE", "TZ", "TERM"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env, nil
}

func (e *Executor) verifyOutsideTrees(ctx context.Context, roots []string) error {
	for _, root := range roots {
		index, err := e.host(ctx, e.config.Git, "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", root, "ls-files", "-v", "-z")
		if err != nil {
			return err
		}
		for _, entry := range strings.Split(index, "\x00") {
			if entry != "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
				return errors.New("outside check has unverified index flags")
			}
		}
		changed, err := e.host(ctx, e.config.Git, "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", root, "status", "--porcelain=v1", "--untracked-files=no")
		if err != nil {
			return err
		}
		if changed != "" {
			return errors.New("outside check requires unchanged tracked files and index")
		}
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink == 0 {
				return nil
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return errors.New("outside check contains a broken or unverified link")
			}
			for _, allowed := range roots {
				if target == allowed || inside(allowed, target) {
					return nil
				}
			}
			name, _ := filepath.Rel(root, path)
			return fmt.Errorf("outside check contains a link outside the checked copies: %s", name)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) outsideMetadataStamp(ctx context.Context, roots []string) (string, error) {
	hash := sha256.New()
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		repo, err := e.repository(ctx, root)
		if err != nil {
			return "", err
		}
		for _, name := range []string{repo.pointer, filepath.Join(repo.git, "HEAD"), filepath.Join(repo.git, "config.worktree"), filepath.Join(repo.common, "config")} {
			info, err := os.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintln(hash, "missing", name)
				continue
			}
			if err != nil {
				return "", err
			}
			if !info.Mode().IsRegular() || info.Size() > 1<<20 {
				return "", errors.New("outside check has unsupported Git metadata")
			}
			file, err := os.Open(name)
			if err != nil {
				return "", err
			}
			contents, readErr := io.ReadAll(io.LimitReader(file, (1<<20)+1))
			if err := errors.Join(readErr, file.Close()); err != nil {
				return "", err
			}
			if len(contents) > 1<<20 {
				return "", errors.New("outside check has unsupported Git metadata")
			}
			fmt.Fprintf(hash, "%s: %x\n", name, sha256.Sum256(contents))
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
