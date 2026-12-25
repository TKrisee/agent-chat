package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/credential/credentialtest"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestMCPOAuthSettingsFlowBindsStateResourceAndRotates(t *testing.T) {
	db := openStore(t, credential.New(credentialtest.New(), t.TempDir()))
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
	o.client = &http.Client{Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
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
	if !callback(origin) || callback(origin) {
		t.Fatal("OAuth callback one-use state violated")
	}
	token, err := o.refresh(ctx, rows[0].ID, resource)
	if err != nil || token.AccessToken != "access-2" {
		t.Fatalf("refresh failed: %v", err)
	}
	stored, err := db.MCPOAuthCredentials(ctx, rows[0].ID, resource)
	if err != nil || stored == nil || stored.Token.RefreshToken != "refresh-2" || tokenRequests != 2 {
		t.Fatal("rotated credentials were not persisted")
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
	db := openStore(t, credential.New(credentialtest.New(), t.TempDir()))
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
	if err := db.SaveMCPOAuth(ctx, id, resource, nil); err != nil {
		t.Fatal(err)
	}
	if response, err := client.Do(request); !errors.Is(err, store.ErrMCPSignInRequired) || requests != 1 {
		if response != nil {
			response.Body.Close()
		}
		t.Fatalf("open proxy sent a request after sign-in became required: %v, requests=%d", err, requests)
	}
	if target, _, err := db.MCPServerForOAuth(ctx, id); err != nil || target != resource {
		t.Fatalf("server could not be looked up for reauthentication: %v", err)
	}
}
