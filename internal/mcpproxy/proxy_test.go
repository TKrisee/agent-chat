package mcpproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScopedMCPProxyHTTPAndStdioIsolation(t *testing.T) {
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
	lead, err := proxy.Open(Scope{ProjectID: "project-one", Role: "lead", CWD: t.TempDir(), Servers: map[string]Upstream{
		"remote": {URL: fixture.URL, Headers: map[string]string{"Authorization": "Bearer synthetic-upstream-finance-secret"}},
	}, Activity: func(server, tool string, active bool) {
		if server == "remote" && tool == "check" {
			activity.Add(1)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer lead.Close()
	cwd := t.TempDir()
	worker, err := proxy.Open(Scope{ProjectID: "project-two", Role: "worker", CWD: cwd, Servers: map[string]Upstream{
		"local": {Command: os.Args[0], Args: []string{"-test.run=^TestMCPStdioFixture$"}, Env: map[string]string{"AGENTCHAT_MCP_FIXTURE": "child"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	if lead.Token() == worker.Token() {
		t.Fatal("shared channel authorization")
	}
	makeClient := func(session *Session) *mcp.ClientSession {
		token := session.Token()
		client := mcp.NewClient(&mcp.Implementation{Name: "fixture-client", Version: "1"}, nil)
		ch, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: downstream.URL, HTTPClient: &http.Client{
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
	leadClient, workerClient := makeClient(lead), makeClient(worker)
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
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatal("stdio process survived session revocation")
	}
	if _, err := workerClient.ListTools(t.Context(), nil); err == nil {
		t.Fatal("revoked bearer was accepted")
	}
}

func TestMCPStdioFixture(t *testing.T) {
	if os.Getenv("AGENTCHAT_MCP_FIXTURE") != "child" {
		return
	}
	if err := os.WriteFile("fixture.pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		os.Exit(2)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "stdio-fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "where", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, err := os.Stat("fixture.pid"); err != nil {
			return nil, fmt.Errorf("synthetic cwd marker is missing")
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "worker-cwd-ok"}}}, nil
	})
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}
