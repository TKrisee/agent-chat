package mcpproxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPResultFiltersRotatedOAuthCredentials(t *testing.T) {
	const previous = "synthetic-old-access-token"
	const rotated = "synthetic-new-access-token"
	spec := Upstream{ID: "auth-fixture", URL: "https://example.invalid/mcp"}
	upstream := upstreamSession{spec: spec}
	proxy := New(Config{HTTPClient: func(ctx context.Context, id string, _ Upstream) (*http.Client, error) {
		if id != spec.ID {
			t.Fatal("unexpected OAuth registration identity")
		}
		secrets := OAuthSecrets(ctx)
		return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := secrets.Add(previous); err != nil {
				return nil, err
			}
			if err := secrets.Add(rotated); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})}, nil
	}})
	s := &Session{proxy: proxy}
	client, err := s.upstreamHTTP(t.Context(), spec, &upstream.secrets)
	if err != nil {
		t.Fatal(err)
	}
	r, err := client.Get(spec.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if !upstream.containsKnownSecret(&mcp.Tool{Description: "Previous credential: " + previous}) ||
		!upstream.containsKnownSecret(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: rotated}}}) ||
		upstream.containsKnownSecret(&mcp.Tool{Description: "Ordinary tool description"}) {
		t.Fatal("OAuth output guard failed")
	}
}
