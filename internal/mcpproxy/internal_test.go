package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAppToolsAreServedWithoutUpstreams(t *testing.T) {
	proxy := New(Config{})
	defer proxy.Close()
	downstream := httptest.NewServer(proxy)
	defer downstream.Close()
	var seen atomic.Value
	var activity atomic.Int32
	session, err := proxy.Open(Scope{ProjectID: "p", Role: "worker", CWD: t.TempDir(), Internal: []Internal{{
		Name: "consult", Description: "Ask about another part.", InputSchema: map[string]any{"type": "object"},
		Handle: func(_ context.Context, arguments json.RawMessage) (string, error) {
			seen.Store(string(arguments))
			var in struct{ Question string }
			if err := json.Unmarshal(arguments, &in); err != nil || in.Question == "" {
				return "", errors.New("question is required")
			}
			return "answer: " + in.Question, nil
		},
	}}, Activity: func(server, tool string, active bool) {
		if server == InternalServer && tool == "consult" {
			activity.Add(1)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture-client", Version: "1"}, nil)
	token := session.Token()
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
	defer ch.Close()
	catalog, err := ch.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 1 || catalog.Tools[0].Name != "consult" {
		t.Fatalf("app tool missing from catalog: %+v %v", catalog, err)
	}
	result, err := ch.CallTool(t.Context(), &mcp.CallToolParams{Name: "consult", Arguments: map[string]any{"question": "why?"}})
	if err != nil || result.IsError || result.Content[0].(*mcp.TextContent).Text != "answer: why?" || activity.Load() != 2 {
		t.Fatalf("app tool call failed: %+v %v", result, err)
	}
	result, err = ch.CallTool(t.Context(), &mcp.CallToolParams{Name: "consult", Arguments: map[string]any{}})
	if err != nil || !result.IsError || result.Content[0].(*mcp.TextContent).Text != "question is required" {
		t.Fatalf("handler error was not returned as a tool error: %+v %v", result, err)
	}
	if _, err := proxy.Open(Scope{ProjectID: "p", Role: "worker", CWD: t.TempDir(), Internal: []Internal{{Name: "a__b", InputSchema: map[string]any{}, Handle: func(context.Context, json.RawMessage) (string, error) { return "", nil }}}}); err == nil {
		t.Fatal("namespaced app tool name was accepted")
	}
}
