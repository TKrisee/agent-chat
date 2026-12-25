package launch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/store"
)

// Controller runs a delivered project the way the operator would by hand:
// the Lead names a file to open, or a start command with the local URL it
// serves, if it serves one. The command runs in the project folder with the operator's own
// environment; the chat opens the URL once it answers.
type Controller struct {
	mu      sync.Mutex
	running map[string]*localServer
	closed  bool
	open    func(context.Context, string) error
}

type localServer struct {
	address string
	ready   bool
	stop    func() error
}

// readyTimeout bounds how long a start command may take to answer its URL.
const readyTimeout = 2 * time.Minute

func New() *Controller {
	return &Controller{running: make(map[string]*localServer), open: platform.OpenWithSystem}
}

func (c *Controller) Launch(ctx context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	spec := target.Spec
	if spec == nil || !filepath.IsAbs(target.Folder) {
		return store.LaunchResult{}, errors.New("no recorded project launch")
	}
	switch spec.Kind {
	case "open":
		file := filepath.Join(target.Folder, filepath.FromSlash(spec.Path))
		if _, err := os.Stat(file); err != nil {
			return store.LaunchResult{}, fmt.Errorf("launch file is missing: %w", err)
		}
		return store.LaunchResult{}, c.open(ctx, file)
	case "run":
		if spec.URL == "" {
			return store.LaunchResult{}, show(target)
		}
		return c.run(ctx, target)
	default:
		return store.LaunchResult{}, errors.New("unsupported project launch kind")
	}
}

func (c *Controller) run(ctx context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	spec := target.Spec
	address, err := url.Parse(spec.URL)
	if err != nil || len(spec.Command) == 0 {
		return store.LaunchResult{}, errors.New("launch needs a start command and a URL")
	}
	ready := address
	if spec.Ready != "" {
		if reference, err := url.Parse(spec.Ready); err == nil {
			ready = address.ResolveReference(reference)
		}
	}
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Dir = target.Folder
	// Servers that read HOST and PORT listen where the launch URL points.
	cmd.Env = append(os.Environ(), "HOST="+address.Hostname(), "PORT="+address.Port())
	group := platform.NewGroup(cmd)
	output := &platform.Tail{}
	cmd.Stdout, cmd.Stderr = output, output
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return store.LaunchResult{}, errors.New("project launcher is closed")
	}
	if current := c.running[target.ProjectID]; current != nil {
		c.mu.Unlock()
		if current.address == address.String() && current.ready {
			return store.LaunchResult{URL: current.address, Running: true}, nil
		}
		return store.LaunchResult{}, errors.New("stop the existing project launch before starting another")
	}
	if err := group.Start(); err != nil {
		c.mu.Unlock()
		return store.LaunchResult{}, fmt.Errorf("start %s: %w", spec.Command[0], err)
	}
	done := make(chan struct{})
	current := &localServer{address: address.String()}
	current.stop = func() error {
		_ = group.End()
		<-done
		return nil
	}
	c.running[target.ProjectID] = current
	c.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		_ = group.End()
		close(done)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.running[target.ProjectID] == current {
			delete(c.running, target.ProjectID)
		}
	}()
	if err := waitReady(ctx, done, ready.String()); err != nil {
		_ = c.stopProject(target.ProjectID, current)
		if last := output.LastLine(); last != "" {
			err = fmt.Errorf("%w: %s", err, last)
		}
		return store.LaunchResult{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[target.ProjectID] != current {
		return store.LaunchResult{}, errors.New("the project stopped before its URL answered")
	}
	current.ready = true
	return store.LaunchResult{URL: current.address, Running: true}, nil
}

// show starts a program with a window of its own, such as a game. It isn't
// tracked: the operator closes the window.
func show(target store.LaunchTarget) error {
	command := target.Spec.Command
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = target.Folder
	group := platform.NewGroup(cmd)
	output := &platform.Tail{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := group.Start(); err != nil {
		return fmt.Errorf("start %s: %w", command[0], err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		_ = group.End()
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s ended at once: %w: %s", command[0], err, output.LastLine())
		}
	case <-time.After(2 * time.Second):
	}
	return nil
}

// waitReady waits until the URL answers any HTTP response.
func waitReady(ctx context.Context, done <-chan struct{}, address string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	client := &http.Client{Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.New("the project did not answer on its URL")
		case <-done:
			return errors.New("the start command exited before its URL answered")
		case <-tick.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
			if err != nil {
				return err
			}
			if response, err := client.Do(req); err == nil {
				_ = response.Body.Close()
				return nil
			}
		}
	}
}

func (c *Controller) stopProject(projectID string, current *localServer) error {
	c.mu.Lock()
	if c.running[projectID] == current {
		delete(c.running, projectID)
	}
	c.mu.Unlock()
	return current.stop()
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
	current := c.running[target.ProjectID]
	c.mu.Unlock()
	if current == nil {
		return store.LaunchResult{}, nil
	}
	return store.LaunchResult{}, c.stopProject(target.ProjectID, current)
}

func (c *Controller) Close() error {
	c.mu.Lock()
	c.closed = true
	servers := make(map[string]*localServer, len(c.running))
	for id, current := range c.running {
		servers[id] = current
	}
	c.mu.Unlock()
	var err error
	for id, current := range servers {
		err = errors.Join(err, c.stopProject(id, current))
	}
	return err
}
