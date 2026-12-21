package mcpproxy

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type upstreamSession struct {
	mu      sync.Mutex
	spec    Upstream
	secrets SecretSet
	client  *mcp.ClientSession
	process *stdioProcess
}

func cloneUpstream(spec Upstream) Upstream {
	spec.Args = slices.Clone(spec.Args)
	spec.Env = maps.Clone(spec.Env)
	spec.Headers = maps.Clone(spec.Headers)
	return spec
}

func validName(value string) bool {
	if value == "" || len(value) > 96 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_.-", r)) {
			return false
		}
	}
	return true
}

func validRegistration(name string, spec Upstream) bool {
	if !validName(name) || (spec.Command == "") == (spec.URL == "") {
		return false
	}
	if spec.Command != "" {
		if len(spec.Headers) != 0 || strings.ContainsRune(spec.Command, 0) || strings.TrimSpace(spec.Command) != spec.Command {
			return false
		}
		for _, arg := range spec.Args {
			if strings.ContainsRune(arg, 0) {
				return false
			}
		}
		for key, val := range spec.Env {
			if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(val, 0) {
				return false
			}
		}
		return true
	}
	target, err := url.Parse(spec.URL)
	return err == nil && len(spec.Args) == 0 && len(spec.Env) == 0 && target.Hostname() != "" &&
		(target.Scheme == "http" || target.Scheme == "https") && target.User == nil && target.Fragment == "" && target.RawQuery == ""
}

func (u *upstreamSession) connect(ctx context.Context, s *Session) (*mcp.ClientSession, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ctx.Err() != nil {
		return nil, errors.New("MCP session closed")
	}
	if u.client != nil {
		return u.client, nil
	}
	spec := u.spec
	var transport mcp.Transport
	if spec.URL != "" {
		client, err := s.upstreamHTTP(ctx, spec, &u.secrets)
		if err != nil {
			return nil, err
		}
		transport = &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: client, MaxEventSize: 1 << 20}
	} else {
		if !s.sameCWD() {
			return nil, errors.New("MCP working directory changed")
		}
		process, stdio, err := startStdio(s.scope.CWD, spec)
		if err != nil {
			return nil, err
		}
		u.process, transport = process, stdio
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agentchat", Version: "1"}, &mcp.ClientOptions{
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			select {
			case s.changed <- struct{}{}:
			default:
			}
		},
	})
	connected, err := client.Connect(ctx, transport, nil)
	if err != nil {
		if u.process != nil {
			_ = u.process.close()
			u.process = nil
		}
		return nil, errors.New("MCP upstream connection failed")
	}
	u.client = connected
	return u.client, nil
}

func (u *upstreamSession) close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.process != nil {
		err := u.process.close()
		if u.client != nil {
			// The owned process cleanup closes both IOTransport pipes before
			// reaping. The SDK may return only the resulting duplicate close.
			_ = u.client.Close()
		}
		return err
	}
	if u.client != nil && u.client.Close() != nil {
		return errors.New("MCP upstream session cleanup failed")
	}
	return nil
}

type originTransport struct {
	origin  *url.URL
	headers map[string]string
	base    http.RoundTripper
}

func (t originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, t.origin.Host) || req.URL.Scheme != t.origin.Scheme {
		return nil, errors.New("MCP upstream origin changed")
	}
	req = req.Clone(req.Context())
	for name, value := range t.headers {
		req.Header.Set(name, value)
	}
	return t.base.RoundTrip(req)
}

func (s *Session) upstreamHTTP(ctx context.Context, spec Upstream, secrets *SecretSet) (*http.Client, error) {
	target, _ := url.Parse(spec.URL) // Checked when the scope was opened.
	var base http.RoundTripper
	if len(spec.Headers) == 0 && s.proxy.cfg.HTTPClient != nil {
		client, err := s.proxy.cfg.HTTPClient(context.WithValue(ctx, secretScopeKey{}, secrets), spec.ID, spec)
		if err != nil {
			return nil, errors.New("MCP upstream authorization unavailable")
		}
		if client != nil {
			base = client.Transport
		}
	}
	if base == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		base = transport
	}
	return &http.Client{Transport: originTransport{origin: target, headers: spec.Headers, base: base},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

type stdioProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	once   sync.Once
	err    error
}

func startStdio(cwd string, spec Upstream) (*stdioProcess, mcp.Transport, error) {
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() || !filepath.IsAbs(cwd) {
		return nil, nil, errors.New("unavailable MCP working directory")
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = cwd
	cmd.Stderr = io.Discard
	// Operators approve configured env explicitly; never inherit app/provider keys.
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"} {
		if _, overridden := spec.Env[name]; !overridden {
			if value, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
		}
	}
	for key, value := range spec.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, errors.New("MCP stdio input unavailable")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, errors.New("MCP stdio output unavailable")
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, nil, errors.New("MCP stdio server did not start")
	}
	process := &stdioProcess{cmd: cmd, stdin: stdin, stdout: stdout}
	return process, &mcp.IOTransport{Reader: stdout, Writer: stdin, MaxLineLength: 1 << 20}, nil
}

func (p *stdioProcess) close() error {
	p.once.Do(func() {
		_ = p.stdin.Close()
		// The leader still belongs to this process until the following Wait.
		if err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			p.err = errors.New("MCP stdio group cleanup failed")
			_ = p.cmd.Process.Kill()
		}
		_ = p.stdout.Close()
		done := make(chan struct{})
		go func() { _ = p.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			p.err = errors.New("MCP stdio process did not exit promptly")
		}
	})
	return p.err
}
