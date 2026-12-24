package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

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
