package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/store"
	"golang.org/x/oauth2"
)

func TestMCPOAuthSettingsFlowBindsStateResourceAndRotates(t *testing.T) {
	db, err := store.OpenWithVault(filepath.Join(t.TempDir(), "oauth.sqlite"), credential.New(credentialtest.New(), t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	const origin = "http://127.0.0.1:8412"
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://login.example.test"
	rows, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {URL: resource}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("set registry: %v", err)
	}
	o := NewMCPOAuth(db, origin)
	tokenRequests := 0
	o.discovery = &http.Client{CheckRedirect: rejectOAuthRedirect, Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		code, body := 200, ""
		header := http.Header{"Content-Type": []string{"application/json"}}
		switch req.URL.String() {
		case resource:
			code = 401
			header.Set("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource/mcp"`)
		case "https://mcp.example.test/.well-known/oauth-protected-resource/mcp":
			body = `{"resource":"` + resource + `","authorization_servers":["` + issuer + `"]}`
		case issuer + "/.well-known/oauth-authorization-server":
			body = `{"issuer":"` + issuer + `","authorization_endpoint":"` + issuer + `/authorize","token_endpoint":"` + issuer + `/token","registration_endpoint":"` + issuer + `/register","code_challenge_methods_supported":["S256"],"token_endpoint_auth_methods_supported":["none"]}`
		case issuer + "/register":
			code = 201
			body = `{"client_id":"test-client","token_endpoint_auth_method":"none"}`
		case issuer + "/token":
			tokenRequests++
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			if tokenRequests == 1 && (req.Form.Get("resource") != resource || req.Form.Get("code_verifier") == "" || req.Form.Get("code") != "one-use-code") {
				return nil, fmt.Errorf("invalid token binding")
			}
			if tokenRequests == 2 && req.Form.Get("refresh_token") != "refresh-1" {
				return nil, fmt.Errorf("invalid refresh input")
			}
			body = fmt.Sprintf(`{"access_token":"access-%d","refresh_token":"refresh-%d","token_type":"Bearer","expires_in":%d}`, tokenRequests, tokenRequests, 1+(tokenRequests-1)*3599)
		default:
			return nil, fmt.Errorf("unexpected OAuth endpoint")
		}
		return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	next, err := o.signIn(ctx, rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := url.Parse(next.URL)
	if err != nil {
		t.Fatal(err)
	}
	if authorization.Query().Get("code_challenge_method") != "S256" || authorization.Query().Get("resource") != resource {
		t.Fatal("authorization URL lacks proof binding")
	}
	query := url.Values{"state": {authorization.Query().Get("state")}, "code": {"one-use-code"}}
	callback := func(host string) bool {
		return o.callback(httptest.NewRequest(http.MethodGet, host+oauthCallbackPath+"?"+query.Encode(), nil)) == nil
	}
	if callback("http://127.0.0.1:8413") || !callback(origin) || callback(origin) {
		t.Fatal("OAuth callback host or one-use state violated")
	}
	_, revision, err := db.MCPServerForOAuth(ctx, rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	token, err := o.refresh(ctx, rows[0].ID, revision, resource)
	if err != nil || token.AccessToken != "access-2" {
		t.Fatalf("refresh failed: %v", err)
	}
	stored, err := db.MCPOAuthCredentials(ctx, rows[0].ID, resource)
	if err != nil || stored == nil || stored.Token.RefreshToken != "refresh-2" || tokenRequests != 2 {
		t.Fatal("rotated credentials were not persisted")
	}
	// The production proxy supplies a private collector. With no collector, the
	// refresh-only client must not send a bearer that would evade filtering.
	unobserved, err := o.HTTPClient(ctx, rows[0].ID, mcpproxy.Upstream{ID: rows[0].ID, URL: resource})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resource, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := unobserved.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("sent a rotated bearer without a response filter")
	}
	if _, err := db.SaveMCPServers(ctx, rows[0].ID, map[string]store.MCPEdit{"fixture": {URL: "https://other.example.test/mcp"}}); err != nil {
		t.Fatal(err)
	}
	stored, err = db.MCPOAuthCredentials(ctx, rows[0].ID, resource)
	if err != nil || stored != nil {
		t.Fatal("changing target did not revoke old OAuth credentials")
	}
}

func TestMCPKnownOAuthServerDoesNotFallbackToAnonymous(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenWithVault(filepath.Join(t.TempDir(), "oauth.sqlite"), credential.New(credentialtest.New(), t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const resource = "https://fixture.example.test/mcp"
	rows, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {URL: resource}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("fixture registration: %v", err)
	}
	id := rows[0].ID
	oauth := NewMCPOAuth(db, "http://127.0.0.1:8412")
	client, err := oauth.HTTPClient(ctx, id, mcpproxy.Upstream{ID: id, URL: resource})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	previous := http.DefaultTransport
	http.DefaultTransport = oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != resource || req.Header.Get("Authorization") != "" {
			t.Fatal("unknown server discovery used the wrong target or credentials")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, resource, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil || requests != 1 {
		t.Fatalf("unknown server failed anonymous discovery: %v", err)
	}
	response.Body.Close()
	_, revision, err := db.MCPServerForOAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMCPOAuth(ctx, id, revision, resource, nil); err != nil {
		t.Fatal(err)
	}
	if response, err := client.Do(request); !errors.Is(err, store.ErrMCPSignInRequired) || requests != 1 {
		if response != nil {
			response.Body.Close()
		}
		t.Fatalf("open proxy sent a request after sign-in became required: %v, requests=%d", err, requests)
	}
	if _, _, err := db.MCPServerForOAuth(ctx, id); err != nil {
		t.Fatalf("server could not be looked up for reauthentication: %v", err)
	}
}

func TestMCPGitHubDeviceRefreshRequiresCompleteRotation(t *testing.T) {
	const fresh = `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"bEaReR","expires_in":28800}`
	for _, test := range []struct {
		name, response string
		valid          bool
	}{
		{"complete", fresh, true},
		{"missing_expiry", strings.Replace(fresh, `,"expires_in":28800`, "", 1), false},
		{"wrong_type", strings.Replace(fresh, "bEaReR", "Other", 1), false},
		{"missing_refresh", strings.Replace(fresh, `"refresh_token":"new-refresh",`, "", 1), false},
		{"same_refresh", strings.Replace(fresh, "new-refresh", "old-refresh", 1), false},
		{"same_access", strings.Replace(fresh, "new-access", "old-access", 1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.OpenWithVault(filepath.Join(t.TempDir(), "oauth.sqlite"), credential.New(credentialtest.New(), t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {URL: githubMCPURL}})
			if err != nil || len(rows) != 1 {
				t.Fatalf("register: %v", err)
			}
			id := rows[0].ID
			_, revision, err := db.MCPServerForOAuth(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			oauth := NewMCPOAuth(db, "http://127.0.0.1:8412")
			defer oauth.Close()
			oauth.device = fakeDeviceSignIn{}
			calls := 0
			oauth.discovery = &http.Client{CheckRedirect: rejectOAuthRedirect, Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != githubTokenURL || req.ParseForm() != nil ||
					req.Form.Get("refresh_token") != "old-refresh" || req.Form.Get("client_secret") != "" {
					t.Fatal("refresh did not use the pinned public-client request")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(test.response)), Request: req}, nil
			})}
			if err := db.SaveMCPOAuth(ctx, id, revision, githubMCPURL, &store.MCPOAuthCredentials{
				Provider: store.MCPOAuthGitHubDevice, Config: oauth.device.Config(),
				Token: oauth2.Token{AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour)},
			}); err != nil {
				t.Fatal(err)
			}
			token, err := oauth.refresh(ctx, id, revision, githubMCPURL)
			if calls != 1 {
				t.Fatalf("refresh exchanges = %d, want 1", calls)
			}
			stored, storeErr := db.MCPOAuthCredentials(ctx, id, githubMCPURL)
			if test.valid {
				if err != nil || storeErr != nil || token == nil || stored == nil ||
					token.AccessToken != "new-access" || stored.Token.RefreshToken != "new-refresh" {
					t.Fatal("valid rotation did not persist")
				}
			} else if err == nil || token != nil || stored != nil || !errors.Is(storeErr, store.ErrMCPSignInRequired) {
				t.Fatal("incomplete rotation did not retire credentials and require sign-in")
			}
		})
	}
}
