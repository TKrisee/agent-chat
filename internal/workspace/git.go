package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const InternalRef = "refs/heads/agentchat/work"

var (
	ErrUnsafe   = errors.New("unsafe Git operation")
	ErrConflict = errors.New("Git conflict requires resolution")
	ErrPending  = errors.New("delivery is pending")
	ErrStale    = errors.New("Git reference moved")
	objectID    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

type Manager struct {
	root        string
	hooks       string
	hooksInfo   os.FileInfo
	checkMu     sync.Mutex
	checksInUse map[string]bool
}

type Project struct {
	Folder         string
	CommonDir      string
	TargetRef      string
	InitialTip     string
	AppCreated     bool
	FolderIdentity string
	CommonIdentity string
	AttachmentID   string
}

type Worktree struct {
	Path         string
	Base         string
	Project      Project
	Identity     string
	SettledHead  string
	SettledCheck bool `json:",omitempty"`
	// Composite is the app-owned composite-* directory that holds this
	// member checkout in a multi-folder layout; empty for a plain worktree.
	Composite string `json:",omitempty"`
}

type Integration struct {
	Worktree  Worktree
	Commit    string
	Conflicts []string
}

type Delivery struct {
	Worktree  Worktree
	TargetRef string
	Parent    string
	Anchor    string
	Tip       string
	Candidate string
	Conflicts []string
}

type Publication struct {
	Status string
	Reason string
}

const (
	Published = "published"
	Pending   = "pending"
	Ready     = "ready"
)

func New(scratchRoot string) (*Manager, error) {
	if !filepath.IsAbs(scratchRoot) {
		return nil, ErrUnsafe
	}
	if err := os.MkdirAll(scratchRoot, 0700); err != nil {
		return nil, err
	}
	root, err := canonicalDir(scratchRoot)
	if err != nil {
		return nil, err
	}
	hooks, err := os.MkdirTemp(root, "hooks-")
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(hooks)
	if err != nil {
		return nil, err
	}
	return &Manager{root: root, hooks: hooks, hooksInfo: info}, nil
}

// Close removes this manager's named empty hook directory. The caller must
// settle its worktree records separately, including on an unclean shutdown.
func (m *Manager) Close() error {
	info, err := os.Lstat(m.hooks)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || !os.SameFile(info, m.hooksInfo) {
		return fmt.Errorf("%w: private hooks directory ownership changed", ErrUnsafe)
	}
	return os.Remove(m.hooks)
}

type gitError struct {
	args   []string
	detail string
	err    error
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.args[0], e.err, e.detail)
}

func (e *gitError) Unwrap() error { return e.err }

func exitCode(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

func (m *Manager) git(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return m.gitAtIndex(ctx, dir, "", stdin, args...)
}

func (m *Manager) gitAtIndex(ctx context.Context, dir, index string, stdin []byte, args ...string) ([]byte, error) {
	return m.gitBounded(ctx, dir, index, stdin, 0, args...)
}

func (m *Manager) gitBounded(ctx context.Context, dir, index string, stdin []byte, limit int, args ...string) ([]byte, error) {
	info, err := os.Lstat(m.hooks)
	if err != nil || !info.IsDir() || !os.SameFile(info, m.hooksInfo) {
		return nil, fmt.Errorf("%w: private hooks directory ownership changed", ErrUnsafe)
	}
	hooks, err := os.ReadDir(m.hooks)
	if err != nil || len(hooks) != 0 {
		return nil, fmt.Errorf("%w: command hooks directory is unavailable or not empty", ErrUnsafe)
	}
	cfg := []string{
		"--literal-pathspecs", "-c", "core.hooksPath=" + m.hooks,
		"-c", "core.fsmonitor=false", "-c", "core.attributesFile=/dev/null",
		"-c", "submodule.recurse=false", "-c", "protocol.allow=never",
		"-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"-c", "user.name=Agent Chat", "-c", "user.email=agent-chat@localhost",
		"-c", "commit.gpgSign=false", "-c", "merge.autoStash=false",
	}
	// check-ignore consumes exact path names but rejects Git's literal-pathspec flag.
	if len(args) > 0 && args[0] == "check-ignore" {
		cfg = cfg[1:]
	}
	cmd := exec.CommandContext(ctx, "git", append(cfg, args...)...)
	cmd.Dir = dir
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1", "GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1")
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	if limit > 0 {
		capture := &boundedGitOutput{remaining: limit}
		cmd.Stdout = capture
		err := cmd.Run()
		if capture.truncated {
			return append(capture.Bytes(), []byte("\n[patch truncated]")...), nil
		}
		if err != nil {
			return nil, &gitError{args: args, detail: strings.TrimSpace(diagnostics.String()), err: err}
		}
		return capture.Bytes(), nil
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, &gitError{args: args, detail: strings.TrimSpace(diagnostics.String()), err: err}
	}
	return out, nil
}

func (m *Manager) line(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := m.git(ctx, dir, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

func (m *Manager) resolve(ctx context.Context, dir, ref string) (string, error) {
	out, err := m.line(ctx, dir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err == nil && !objectID.MatchString(out) {
		return "", ErrUnsafe
	}
	return out, err
}

func canonicalDir(path string) (string, error) {
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	actual, err = filepath.Abs(actual)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(actual)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrUnsafe
	}
	return actual, nil
}

func splitNUL(out []byte) []string {
	if len(out) == 0 {
		return []string{}
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}
