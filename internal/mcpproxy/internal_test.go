package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAppToolsAreServedWithoutUpstreams(t *testing.T) {
	proxy := New(Config{})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	session, err := proxy.Open(Scope{CWD: t.TempDir(), Internal: []Internal{{
		Name: "ask", Description: "Ask about another part.", InputSchema: map[string]any{"type": "object"},
		Handle: func(_ context.Context, arguments json.RawMessage) (string, error) {
			var in struct{ Question string }
			if err := json.Unmarshal(arguments, &in); err != nil || in.Question == "" {
				return "", errors.New("question is required")
			}
			return "answer: " + in.Question, nil
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ch := agentClient(t, downstream.URL, session)
	catalog, err := ch.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 1 || catalog.Tools[0].Name != "ask" {
		t.Fatalf("app tool missing from catalog: %+v %v", catalog, err)
	}
	result, err := ch.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{"question": "why?"}})
	if err != nil || result.IsError || result.Content[0].(*mcp.TextContent).Text != "answer: why?" {
		t.Fatalf("app tool call failed: %+v %v", result, err)
	}
	result, err = ch.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{}})
	if err != nil || !result.IsError || result.Content[0].(*mcp.TextContent).Text != "question is required" {
		t.Fatalf("handler error was not returned as a tool error: %+v %v", result, err)
	}
}

// An agent can end in the middle of a call that nobody answers any more.
func TestClosingASessionEndsItsOpenCall(t *testing.T) {
	t.Parallel()
	silent := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	called := make(chan struct{}, 2)
	server.AddTool(&mcp.Tool{Name: "wait", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called <- struct{}{}
		return nil, silent(t.Context()) // it doesn't hear that nobody waits any more
	})
	remote := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(remote.CloseClientConnections)
	proxy := New(Config{})
	downstream := httptest.NewServer(proxy)
	t.Cleanup(downstream.CloseClientConnections)
	for _, tool := range []string{"remote__wait", "own"} {
		session, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{"remote": {URL: remote.URL}}, Internal: []Internal{{
			Name: "own", InputSchema: map[string]any{"type": "object"},
			Handle: func(ctx context.Context, _ json.RawMessage) (string, error) {
				called <- struct{}{}
				return "", silent(ctx)
			},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		agent := agentClient(t, downstream.URL, session)
		if _, err := agent.ListTools(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = agent.CallTool(t.Context(), &mcp.CallToolParams{Name: tool}) }()
		<-called
		closed := make(chan struct{})
		go func() { _ = session.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(8 * time.Second):
			t.Fatalf("closing waits for the call of %s", tool)
		}
	}
}

// A server's program can run without ever answering.
func TestASilentServerLeavesTheOtherTools(t *testing.T) {
	was := connectTime
	connectTime = time.Second
	defer func() { connectTime = was }()
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "check", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	remote := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer remote.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only then does it notice that nobody waits any more
		<-r.Context().Done()
	}))
	defer silent.Close()
	proxy := New(Config{})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	session, err := proxy.Open(Scope{CWD: t.TempDir(), Servers: map[string]Upstream{"remote": {URL: remote.URL}, "silent": {URL: silent.URL}}, Internal: []Internal{{
		Name: "own", InputSchema: map[string]any{"type": "object"},
		Handle: func(context.Context, json.RawMessage) (string, error) { return "", nil },
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	agent := agentClient(t, downstream.URL, session)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	catalog, err := agent.ListTools(ctx, nil)
	if err != nil || len(catalog.Tools) != 2 {
		t.Fatalf("a silent server took the other tools along: %+v %v", catalog, err)
	}
	if result, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "remote__check"}); err != nil || result.IsError {
		t.Fatalf("a connection must outlast the time for starting: %+v %v", result, err)
	}
}
