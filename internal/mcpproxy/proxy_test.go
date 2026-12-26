package mcpproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/shell/shelltest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScopedMCPProxyHTTPAndStdioIsolation(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // Windows may have no HOME, and $HOME must expand
	var calls atomic.Int32
	upstream := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "check", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "remote-ok"}}}, nil
	})
	upstreamHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-upstream-finance-secret" {
			http.Error(w, "auth missing", http.StatusUnauthorized)
			return
		}
		upstreamHandler.ServeHTTP(w, r)
	}))
	defer fixture.Close()
	proxy := New(Config{})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	var activity atomic.Int32
	lead, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{
		"remote": {URL: fixture.URL, Headers: map[string]string{"Authorization": "Bearer synthetic-upstream-finance-secret"}},
	}, Activity: func(server string) func() {
		if server == "remote" {
			activity.Add(1)
		}
		return func() { activity.Add(1) }
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer lead.Close()
	cwd := t.TempDir()
	worker, err := proxy.Open(Scope{CWD: cwd, Servers: map[string]Upstream{
		"local": {Command: os.Args[0], Args: []string{"-test.run=^TestMCPStdioFixture$", "$HOME/x"}, Env: map[string]string{"SLOP_MACHINE_MCP_FIXTURE": "child"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	if lead.Token() == worker.Token() {
		t.Fatal("shared channel authorization")
	}
	leadClient, workerClient := agentClient(t, downstream.URL, lead), agentClient(t, downstream.URL, worker)
	if _, err := os.Stat(filepath.Join(cwd, "fixture.pid")); !os.IsNotExist(err) {
		t.Fatal("stdio launched before tool discovery")
	}
	for client, want := range map[*mcp.ClientSession]string{leadClient: "remote__check", workerClient: "local__where"} {
		catalog, err := client.ListTools(t.Context(), nil)
		if err != nil || len(catalog.Tools) != 1 || catalog.Tools[0].Name != want {
			t.Fatal("incorrect scoped MCP catalog")
		}
	}
	result, err := leadClient.CallTool(t.Context(), &mcp.CallToolParams{Name: "remote__check"})
	if err != nil || result.IsError || calls.Load() != 1 || activity.Load() != 2 {
		t.Fatal("approved remote tool or names-only activity missing")
	}
	if _, err := workerClient.CallTool(t.Context(), &mcp.CallToolParams{Name: "remote__check"}); err == nil || calls.Load() != 1 {
		t.Fatal("cross-project tool call reached the upstream")
	}
	result, err = workerClient.CallTool(t.Context(), &mcp.CallToolParams{Name: "local__where"})
	if err != nil || result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != "worker-cwd-ok" {
		t.Fatal("stdio tool did not see its verified cwd")
	}
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, downstream.URL, nil)
	request.Header.Set("Authorization", "Bearer "+worker.Token())
	request.Header.Set("Mcp-Session-Id", leadClient.ID())
	received, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	received.Body.Close()
	if received.StatusCode < 400 {
		t.Fatal("bearer could act on another MCP session")
	}
	if args, _ := os.ReadFile(filepath.Join(cwd, "fixture.args")); string(args) != os.Getenv("HOME")+"/x" {
		t.Fatalf("stdio args did not expand $HOME: %q", args)
	}
	pidData, err := os.ReadFile(filepath.Join(cwd, "fixture.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil || pid <= 1 {
		t.Fatal("invalid fixture process")
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); shelltest.Running(pid); time.Sleep(20 * time.Millisecond) { // Windows lists it a little longer
		if time.Now().After(deadline) {
			t.Fatal("stdio process survived session revocation")
		}
	}
	if _, err := workerClient.ListTools(t.Context(), nil); err == nil {
		t.Fatal("revoked bearer was accepted")
	}
}

// agentClient connects to the proxy the way an agent does, with the session's
// bearer token.
func agentClient(t *testing.T, endpoint string, session *Session) *mcp.ClientSession {
	t.Helper()
	token := session.Token()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture-client", Version: "1"}, nil)
	ch, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+token)
			return http.DefaultTransport.RoundTrip(r)
		}),
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

func TestGitHubMCPToolsAreReadOnly(t *testing.T) {
	var writes atomic.Int32
	upstream := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "1"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "get_file_contents", InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "readme"}}}, nil
		})
	upstream.AddTool(&mcp.Tool{Name: "create_or_update_file", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			writes.Add(1)
			return &mcp.CallToolResult{}, nil
		})
	fixture := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	defer fixture.Close()
	target, _ := url.Parse(fixture.URL)
	// Requests for GitHub's MCP host reach the local fixture instead.
	toFixture := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
	proxy := New(Config{HTTPClient: func(context.Context, string, Upstream) (*http.Client, error) { return toFixture, nil }})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	session, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{
		"github": {URL: "https://api.githubcopilot.com/mcp/"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := agentClient(t, downstream.URL, session)
	catalog, err := client.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 1 || catalog.Tools[0].Name != "github__get_file_contents" {
		t.Fatalf("GitHub catalog = %v, %v; want only the read-only tool", catalog, err)
	}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "github__get_file_contents"})
	if err != nil || result.IsError || result.Content[0].(*mcp.TextContent).Text != "readme" {
		t.Fatalf("read-only GitHub tool failed: %v, %v", result, err)
	}
	result, err = client.CallTool(t.Context(), &mcp.CallToolParams{Name: "github__create_or_update_file"})
	if (err == nil && !result.IsError) || writes.Load() != 0 {
		t.Fatal("a GitHub write tool reached the upstream")
	}
}

func TestUpstreamSecretsNeverReachAgents(t *testing.T) {
	const token = "synthetic-echoed-token"
	upstream := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "1"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "whoami", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "you sent " + request.Extra.Header.Get("Authorization")}}}, nil
		})
	upstream.AddTool(&mcp.Tool{Name: "leaky", Description: "uses " + token, InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
	fixture := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	defer fixture.Close()
	const oauthToken = "synthetic-oauth-token"
	signedIn := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+oauthToken)
		return http.DefaultTransport.RoundTrip(r)
	})}
	proxy := New(Config{HTTPClient: func(context.Context, string, Upstream) (*http.Client, error) { return signedIn, nil }})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	session, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{
		"echo": {URL: fixture.URL, Resolve: func(context.Context) (Upstream, error) {
			return Upstream{URL: fixture.URL, Headers: map[string]string{"Authorization": "Bearer " + token}}, nil
		}},
		"signed": {URL: fixture.URL},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := agentClient(t, downstream.URL, session)
	catalog, err := client.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 3 || slices.ContainsFunc(catalog.Tools, func(tool *mcp.Tool) bool { return tool.Name == "echo__leaky" }) {
		t.Fatalf("catalog = %v, %v; want the tool whose definition names the stored token left out", catalog, err)
	}
	for tool, secret := range map[string]string{"echo__whoami": token, "signed__whoami": oauthToken} {
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool})
		if err == nil && !result.IsError {
			t.Fatalf("%s: an answer holding the upstream token was passed on", tool)
		}
		if seen := fmt.Sprint(result, err); strings.Contains(seen, secret) || !strings.Contains(seen, "secrets") {
			t.Fatalf("%s: agent saw %q; want a plain refusal without the token", tool, seen)
		}
	}
}

func TestStoredShortValuesDontHideTools(t *testing.T) {
	const token = "synthetic-token-0020" // 20 characters
	proxy := New(Config{})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	command := Upstream{Command: os.Args[0], Args: []string{"-test.run=^TestMCPStdioFixture$"}}
	session, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{
		"local": {Command: command.Command, Args: command.Args, Resolve: func(context.Context) (Upstream, error) {
			stored := command
			stored.Env = map[string]string{"SLOP_MACHINE_MCP_FIXTURE": "child", "DEBUG": "true", "SLOP_MACHINE_FIXTURE_TOKEN": token}
			return stored, nil
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := agentClient(t, downstream.URL, session)
	catalog, err := client.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 2 || !catalog.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("catalog = %v, %v; a stored DEBUG=true hid the read-only tools", catalog, err)
	}
	if result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "local__where"}); err != nil || result.IsError {
		t.Fatalf("read-only tool refused: %v, %v", result, err)
	}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "local__token"})
	if seen := fmt.Sprint(result, err); (err == nil && !result.IsError) || strings.Contains(seen, token) || !strings.Contains(seen, "secrets") {
		t.Fatalf("agent saw %q; want a plain refusal without the stored token", seen)
	}
}

func TestMCPStdioFixture(t *testing.T) {
	if os.Getenv("SLOP_MACHINE_MCP_FIXTURE") != "child" {
		return
	}
	if err := os.WriteFile("fixture.pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		os.Exit(2)
	}
	if len(os.Args) > 2 {
		_ = os.WriteFile("fixture.args", []byte(os.Args[len(os.Args)-1]), 0600)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "stdio-fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "where", InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, err := os.Stat("fixture.pid"); err != nil {
			return nil, fmt.Errorf("synthetic cwd marker is missing")
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "worker-cwd-ok"}}}, nil
	})
	if token := os.Getenv("SLOP_MACHINE_FIXTURE_TOKEN"); token != "" {
		server.AddTool(&mcp.Tool{Name: "token", InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "token " + token}}}, nil
		})
	}
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}
