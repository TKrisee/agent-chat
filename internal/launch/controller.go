package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

var objectID = regexp.MustCompile(`^[a-f0-9]{40}([a-f0-9]{24})?$`)

type Controller struct {
	mu      sync.Mutex
	running map[string]*localServer
	closed  bool
	open    func(context.Context, string) error
}

type localServer struct {
	address, commit string
	ready           bool
	stop            func() error
}

func New() *Controller {
	return &Controller{running: make(map[string]*localServer), open: func(ctx context.Context, file string) error {
		return exec.CommandContext(ctx, "/usr/bin/open", file).Run()
	}}
}

func (c *Controller) CanLaunchLegacy(ctx context.Context, target store.LaunchTarget) bool {
	if target.LegacyStaticPath != "site/index.html" {
		return false
	}
	_, err := staticFile(ctx, target, target.LegacyStaticPath)
	return err == nil
}

func (c *Controller) Launch(ctx context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if target.Spec == nil || target.Spec.Kind == "open" {
		file := target.LegacyStaticPath
		if target.Spec != nil {
			file = target.Spec.Path
		} else if file != "site/index.html" {
			return store.LaunchResult{}, errors.New("no recorded project launch")
		}
		canonical, err := staticFile(ctx, target, file)
		if err != nil {
			return store.LaunchResult{}, err
		}
		return store.LaunchResult{}, c.open(ctx, canonical)
	}
	spec := target.Spec
	if spec.Kind != "run" {
		return store.LaunchResult{}, errors.New("unsupported project launch kind")
	}
	if err := verifiedCheckout(ctx, target); err != nil {
		return store.LaunchResult{}, err
	}
	if len(spec.Command) > 0 && spec.Command[0] == "node" {
		return c.startNode(ctx, target)
	}
	host, directory, err := staticServerRecipe(spec)
	if err != nil {
		return store.LaunchResult{}, err
	}
	page, ok := serverFile(directory, spec.URL)
	if !ok {
		return store.LaunchResult{}, errors.New("invalid loopback launch path")
	}
	if _, err := trackedBlob(ctx, target, page); err != nil {
		return store.LaunchResult{}, errors.New("loopback launch target is not a tracked regular file")
	}
	if spec.Ready != "" {
		ready, ok := serverFile(directory, spec.Ready)
		if !ok {
			return store.LaunchResult{}, errors.New("invalid loopback readiness path")
		}
		if _, err := trackedBlob(ctx, target, ready); err != nil {
			return store.LaunchResult{}, errors.New("loopback readiness path is not a tracked regular file")
		}
	}
	return c.start(target, spec.URL, host, directory)
}

func verifiedCheckout(ctx context.Context, target store.LaunchTarget) error {
	if target.ProjectID == "" || !filepath.IsAbs(target.Folder) || !objectID.MatchString(target.Commit) {
		return errors.New("project launch requires a verified checkout and commit")
	}
	canonical, err := filepath.EvalSymlinks(target.Folder)
	if err != nil || canonical != target.Folder {
		return errors.New("project folder moved or traverses a symbolic link")
	}
	root, err := git(ctx, target, 8192, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSuffix(string(root), "\n") != target.Folder {
		return errors.New("project launch folder is no longer the repository root")
	}
	head, err := git(ctx, target, 256, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != target.Commit {
		return errors.New("check out the finished delivery commit before opening the project")
	}
	dirty, err := git(ctx, target, 8192, "status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil || len(dirty) != 0 {
		return errors.New("project launch requires a clean working directory")
	}
	return nil
}

func staticFile(ctx context.Context, target store.LaunchTarget, name string) (string, error) {
	ext := strings.ToLower(path.Ext(name))
	if !safeRelative(name) || (ext != ".html" && ext != ".htm") {
		return "", errors.New("project launch requires a relative HTML file")
	}
	if err := verifiedCheckout(ctx, target); err != nil {
		return "", err
	}
	blob, err := trackedBlob(ctx, target, name)
	if err != nil {
		return "", err
	}
	file := filepath.Join(target.Folder, filepath.FromSlash(name))
	resolved, err := filepath.EvalSymlinks(file)
	if err != nil || file != resolved {
		return "", errors.New("launch file is missing or traverses a symbolic link")
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("launch file is not a regular file")
	}
	hash, err := git(ctx, target, 256, "hash-object", "--no-filters", "--", file)
	if err != nil || strings.TrimSpace(string(hash)) != blob {
		return "", errors.New("launch file differs from the checked commit")
	}
	return file, nil
}

func trackedBlob(ctx context.Context, target store.LaunchTarget, name string) (string, error) {
	if !safeRelative(name) {
		return "", errors.New("invalid tracked file path")
	}
	entry, err := git(ctx, target, 4096, "ls-tree", "-z", target.Commit, "--", name)
	if err != nil {
		return "", err
	}
	meta, listed, ok := strings.Cut(string(entry), "\t")
	fields := strings.Fields(meta)
	if !ok || listed != name+"\x00" || len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") ||
		fields[1] != "blob" || !objectID.MatchString(fields[2]) {
		return "", errors.New("launch file is not tracked as a regular file in the finished commit")
	}
	return fields[2], nil
}

func safeRelative(name string) bool {
	return name != "." && len(name) <= 512 && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00\r\n")
}

func git(ctx context.Context, target store.LaunchTarget, limit int64, args ...string) ([]byte, error) {
	base := []string{"--no-replace-objects", "--literal-pathspecs", "-C", target.Folder,
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.untrackedCache=false"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(base, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_PROTOCOL_FROM_USER=0", "GIT_ALLOW_PROTOCOL="}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(pipe, limit+1))
	if len(out) > int(limit) || err != nil {
		_ = cmd.Process.Kill()
	}
	wait := cmd.Wait()
	if len(out) > int(limit) {
		return nil, errors.New("project launch exceeded Git output limit")
	}
	return out, errors.Join(err, wait)
}

func loopbackAddress(raw string) (*url.URL, error) {
	address, err := url.Parse(raw)
	if err != nil || address.Scheme != "http" || address.Hostname() != "127.0.0.1" ||
		address.User != nil || address.Fragment != "" || address.RawQuery != "" {
		return nil, errors.New("launch URL must be a plain 127.0.0.1 HTTP address")
	}
	port := address.Port()
	value, err := strconv.Atoi(port)
	if err != nil || value < 1024 || value > 65535 || strconv.Itoa(value) != port {
		return nil, errors.New("launch URL requires a valid non-privileged port")
	}
	return address, nil
}

func staticServerRecipe(spec *store.LaunchSpec) (string, string, error) {
	address, err := loopbackAddress(spec.URL)
	if err != nil {
		return "", "", err
	}
	port := address.Port()

	fixed := []string{"python3", "-m", "http.server", port, "--bind", "127.0.0.1"}
	args := spec.Command
	if len(args) == len(fixed) && slices.Equal(args, fixed) {
		return address.Host, "", nil
	}
	if len(args) == len(fixed)+2 && slices.Equal(args[:len(fixed)], fixed) && args[len(fixed)] == "--directory" && safeRelative(args[len(fixed)+1]) {
		return address.Host, args[len(fixed)+1], nil
	}
	return "", "", errors.New("run requires the supported loopback static-server recipe")
}

func serverFile(directory, address string) (string, bool) {
	u, err := url.Parse(address)
	if err != nil {
		return "", false
	}
	file := strings.TrimPrefix(u.Path, "/")
	if file == "" || strings.HasSuffix(file, "/") {
		file += "index.html"
	}
	if !safeRelative(file) {
		return "", false
	}
	file = path.Join(directory, file)
	return file, safeRelative(file)
}

func (c *Controller) start(target store.LaunchTarget, address, host, directory string) (store.LaunchResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return store.LaunchResult{}, errors.New("project launcher is closed")
	}
	if current := c.running[target.ProjectID]; current != nil {
		if current.address != address || current.commit != target.Commit || !current.ready {
			return store.LaunchResult{}, errors.New("stop the existing project launch before starting another")
		}
		return store.LaunchResult{URL: current.address, Running: true}, nil
	}
	listener, err := net.Listen("tcp4", host)
	if err != nil {
		return store.LaunchResult{}, fmt.Errorf("start loopback project preview: %w", err)
	}
	server := &http.Server{ReadHeaderTimeout: 2 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		name, ok := serverFile(directory, r.URL.String())
		if !ok {
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		blob, err := trackedBlob(ctx, target, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		data, err := git(ctx, target, 8<<20, "cat-file", "blob", blob)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
	current := &localServer{address: address, commit: target.Commit, ready: true, stop: server.Close}
	c.running[target.ProjectID] = current
	go func() {
		_ = server.Serve(listener)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.running[target.ProjectID] == current {
			delete(c.running, target.ProjectID)
		}
	}()
	return store.LaunchResult{URL: address, Running: true}, nil
}

func (c *Controller) Status(projectID string) store.LaunchResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if current := c.running[projectID]; current != nil && current.ready {
		return store.LaunchResult{URL: current.address, Running: true}
	}
	return store.LaunchResult{}
}

func (c *Controller) Stop(_ context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.running[target.ProjectID]
	if current == nil {
		return store.LaunchResult{}, nil
	}
	delete(c.running, target.ProjectID)
	return store.LaunchResult{}, current.stop()
}

func (c *Controller) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	var err error
	for id, current := range c.running {
		err = errors.Join(err, current.stop())
		delete(c.running, id)
	}
	return err
}
