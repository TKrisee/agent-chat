package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

type claudeCheckScript struct {
	command, root, invocation string
	cleanup                   sync.Once
	revoked                   bool
	cleanupErr                error
}

func (check *claudeCheckScript) remove() error {
	if check == nil {
		return nil
	}
	check.cleanup.Do(func() { check.cleanupErr = (workerScratch{path: check.root}).remove() })
	return check.cleanupErr
}

// WorkerCheckInvocation reserves Claude's immutable per-channel invocation.
// Other providers retain the original shell input. Call before the first turn.
func WorkerCheckInvocation(channel Channel, command string) (string, error) {
	channel = unwrapRunnerChannel(channel)
	if routed, ok := channel.(*routedChannel); ok {
		return WorkerCheckInvocation(routed.Channel, command)
	}
	if claude, ok := channel.(*claudeChannel); ok {
		return claude.bindCheck(command)
	}
	return command, nil
}

func (s *claudeChannel) bindCheck(command string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ErrDisconnected
	}
	if !s.opts.workerNetworkEnabled() {
		return "", errors.New("Claude check requires a writable worker shell")
	}
	if len(command) > 128<<10 || strings.TrimSpace(command) == "" || strings.ContainsRune(command, 0) {
		return "", errors.New("invalid Claude planned check")
	}
	if s.plannedScript != nil {
		if s.plannedScript.revoked || s.plannedScript.command != command {
			s.plannedScript.revoked = true
			return "", ErrChannelPolicyChanged
		}
		return s.plannedScript.invocation, nil
	}
	if s.cmd != nil {
		return "", ErrChannelPolicyChanged
	}
	tempRoot, err := claudeCheckTempRoot()
	if err != nil {
		return "", err
	}
	root, err := os.MkdirTemp(tempRoot, "agentchat-claude-check-")
	if err != nil {
		return "", errors.New("cannot allocate private Claude check scratch")
	}
	script := &claudeCheckScript{root: root, command: command}
	if err := script.prepare(s.opts.WritableRoot, s.home); err != nil {
		return "", errors.Join(err, script.remove())
	}
	s.plannedScript = script
	return script.invocation, nil
}

func claudeCheckTempRoot() (string, error) {
	var expected string
	switch runtime.GOOS {
	case "darwin":
		expected = "/private/tmp"
	case "linux":
		expected = "/tmp"
	default:
		return "", errors.New("Claude check scratch is unsupported on this platform")
	}
	// The check path becomes a literal native Bash permission. Never use
	// TMPDIR or an unexpected symlink target that can alter that rule.
	canonical, err := filepath.EvalSymlinks(expected)
	if err != nil || canonical != expected {
		return "", errors.New("unexpected Claude check system temp root")
	}
	if info, err := os.Stat(canonical); err != nil || !info.IsDir() {
		return "", errors.New("Claude check system temp root is unavailable")
	}
	return canonical, nil
}

func quoteCheckArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (check *claudeCheckScript) prepare(cwd, home string) error {
	private := filepath.Join(check.root, "private")
	scratch := filepath.Join(check.root, "scratch")
	for _, name := range []string{private, filepath.Join(scratch, "home"), filepath.Join(scratch, "tmp"), filepath.Join(scratch, "cache")} {
		if err := os.MkdirAll(name, 0700); err != nil {
			return fmt.Errorf("create Claude check scratch: %w", err)
		}
	}
	path := filepath.Join(private, "check.sh")
	script := "cd " + quoteCheckArgument(cwd) + " || exit 97\n" +
		claudeShellExports(scratch, home) +
		"/bin/sh -c " + quoteCheckArgument(check.command) + " || exit 97\n"
	if err := os.WriteFile(path, []byte(script), 0400); err != nil {
		return fmt.Errorf("write Claude check script: %w", err)
	}
	check.invocation = "/bin/sh " + path
	return nil
}
