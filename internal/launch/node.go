package launch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

func nodeRecipe(spec *store.LaunchSpec) (*url.URL, *url.URL, string, error) {
	address, err := loopbackAddress(spec.URL)
	if err != nil {
		return nil, nil, "", err
	}
	if len(spec.Command) != 2 || spec.Command[0] != "node" || !safeRelative(spec.Command[1]) {
		return nil, nil, "", errors.New("Node launch requires exactly node followed by a tracked JavaScript file")
	}
	entry := spec.Command[1]
	if ext := path.Ext(entry); ext != ".js" && ext != ".mjs" && ext != ".cjs" {
		return nil, nil, "", errors.New("Node launch entry must be a JavaScript file")
	}
	ready := address
	if spec.Ready != "" {
		reference, err := url.Parse(spec.Ready)
		if err != nil {
			return nil, nil, "", errors.New("invalid Node readiness URL")
		}
		proposed := address.ResolveReference(reference)
		ready, err = loopbackAddress(proposed.String())
		if err != nil || ready.Host != address.Host {
			return nil, nil, "", errors.New("Node readiness URL must use the same local port")
		}
	}
	return address, ready, entry, nil
}

func (c *Controller) startNode(ctx context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	spec := target.Spec
	address, ready, entry, err := nodeRecipe(spec)
	if err != nil {
		return store.LaunchResult{}, err
	}
	if _, err := trackedBlob(ctx, target, entry); err != nil {
		return store.LaunchResult{}, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return store.LaunchResult{}, errors.New("Node executable is not installed")
	}
	node, err = filepath.EvalSymlinks(node)
	if err != nil || !filepath.IsAbs(node) {
		return store.LaunchResult{}, errors.New("could not verify the installed Node executable")
	}
	root := filepath.Dir(filepath.Dir(node))
	switch root {
	case "/", "/usr", "/usr/local", "/opt/homebrew":
		return store.LaunchResult{}, errors.New("Node executable does not identify a narrow installation root")
	}

	stage, err := os.MkdirTemp("/private/tmp", "agentchat-project-run-")
	if err != nil {
		return store.LaunchResult{}, err
	}
	owned := false
	defer func() {
		if !owned {
			_ = os.RemoveAll(stage)
		}
	}()
	work := filepath.Join(stage, "project")
	scratch := filepath.Join(stage, "runtime")
	for _, dir := range []string{work, scratch} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return store.LaunchResult{}, err
		}
	}
	if err := snapshotNodeProject(ctx, target, work); err != nil {
		return store.LaunchResult{}, err
	}

	profile := fmt.Sprintf(`(version 1)
(allow default)
(deny file-read-data (subpath "/Users") (subpath "/Volumes") (subpath "/opt") (subpath "/usr/local") (subpath "/Applications") (subpath "/Library") (subpath "/private/etc") (subpath "/private/tmp") (subpath "/private/var/folders") (subpath "/private/var/root") (subpath %q))
(allow file-read-data (literal "/private/etc/localtime"))
(deny file-write* process-exec process-fork network*)
(allow file-read-data (subpath %q) (subpath %q))
(allow file-write* (subpath %q))
(allow process-exec (literal %q))
(allow network-bind (local tcp "localhost:%s"))
(allow network-inbound (local tcp "localhost:%s"))`, target.Folder, stage, root, scratch, node, address.Port(), address.Port())
	cmd := exec.Command("/usr/bin/sandbox-exec", "-p", profile, node, "--permission", "--allow-fs-read="+work,
		"--allow-fs-write="+scratch, "--", filepath.Join(work, filepath.FromSlash(entry)))
	cmd.Dir = work
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + scratch, "TMPDIR=" + scratch,
		"HOST=127.0.0.1", "PORT=" + address.Port(), "NODE_ENV=development"}

	done := make(chan struct{})
	current := &localServer{address: address.String(), commit: target.Commit}
	current.stop = func() error {
		err := cmd.Process.Kill()
		<-done
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return store.LaunchResult{}, errors.New("project launcher is closed")
	}
	if existing := c.running[target.ProjectID]; existing != nil {
		c.mu.Unlock()
		return store.LaunchResult{}, errors.New("stop the existing project launch before starting another")
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return store.LaunchResult{}, err
	}
	if err := cmd.Start(); err != nil {
		c.mu.Unlock()
		return store.LaunchResult{}, fmt.Errorf("start sandboxed Node server: %w", err)
	}
	owned = true
	c.running[target.ProjectID] = current
	c.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		_ = os.RemoveAll(stage)
		close(done)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.running[target.ProjectID] == current {
			delete(c.running, target.ProjectID)
		}
	}()
	if err := waitNodeLaunch(ctx, done, cmd.Process.Pid, ready, func() string { return cmd.ProcessState.String() }); err != nil {
		_ = current.stop()
		return store.LaunchResult{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[target.ProjectID] != current || c.closed {
		return store.LaunchResult{}, errors.New("Node server stopped before launch was ready")
	}
	current.ready = true
	return store.LaunchResult{URL: current.address, Running: true}, nil
}

func snapshotNodeProject(ctx context.Context, target store.LaunchTarget, work string) error {
	entries, err := git(ctx, target, 1<<20, "ls-tree", "-r", "-z", "--full-tree", target.Commit)
	if err != nil {
		return errors.New("cannot enumerate the finished commit for the Node launch")
	}
	list := strings.Split(strings.TrimSuffix(string(entries), "\x00"), "\x00")
	if len(list) > 1024 {
		return errors.New("Node launch exceeds the snapshot file limit")
	}
	var budget int64 = 32 << 20
	for _, entry := range list {
		meta, rel, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || !safeRelative(rel) || len(fields) != 3 || !objectID.MatchString(fields[2]) ||
			fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return errors.New("Node launch supports only regular tracked files")
		}
		body, err := git(ctx, target, budget, "cat-file", "blob", fields[2])
		if err != nil {
			return errors.New("cannot read the finished commit within the Node snapshot byte limit")
		}
		budget -= int64(len(body))
		file := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(file, body, 0600); err != nil {
			return err
		}
	}
	return nil
}

func waitNodeLaunch(ctx context.Context, done <-chan struct{}, pid int, ready *url.URL, exitStatus func() string) error {
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	listener := "n127.0.0.1:" + ready.Port()
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.New("Node server did not become ready on its declared loopback URL")
		case <-done:
			return fmt.Errorf("sandboxed Node server stopped before readiness (%s)", exitStatus())
		case <-tick.C:
			command := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid),
				"-iTCP@127.0.0.1:"+ready.Port(), "-sTCP:LISTEN", "-Fn")
			out, err := command.Output()
			if err != nil || !strings.Contains("\n"+string(out)+"\n", "\n"+listener+"\n") {
				continue
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ready.String(), nil)
			if err != nil {
				return err
			}
			response, err := client.Do(req)
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode >= 200 && response.StatusCode < 300 {
					return nil
				}
			}
		}
	}
}
