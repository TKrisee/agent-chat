package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

const (
	testGitHubResource = `{"resource":"https://api.githubcopilot.com/mcp/","authorization_servers":["https://github.com/login/oauth"]}`
	testGitHubIssuer   = `{"issuer":"https://github.com/login/oauth","device_authorization_endpoint":"https://github.com/login/device/code","token_endpoint":"https://github.com/login/oauth/access_token","grant_types_supported":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"]}`
	testGitHubCode     = `{"device_code":"private-code","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":7}`
	testGitHubToken    = `{"access_token":"private-access","refresh_token":"private-refresh","token_type":"bearer","expires_in":28800}`
)

func githubTestResponse(req *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: 200, Request: req, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func githubTestProvider(t *testing.T, handle func(*http.Request) string) githubDeviceProvider {
	t.Helper()
	return githubDeviceProvider{clientID: "test-app", client: &http.Client{Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.RawQuery != "" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("unexpected credential in URL or headers")
		}
		return githubTestResponse(req, handle(req)), nil
	})}}
}

func githubTestChallenge() http.Header {
	h := http.Header{}
	h.Set("WWW-Authenticate", `Bearer error="invalid_request", resource_metadata="https://api.githubcopilot.com/.well-known/oauth-protected-resource/mcp/"`)
	return h
}

func TestGitHubDeviceDiscoveryPinsResourceAndIssuer(t *testing.T) {
	ctx := t.Context()
	requests := 0
	resource, issuer := testGitHubResource, testGitHubIssuer
	p := githubTestProvider(t, func(req *http.Request) string {
		requests++
		if req.Method != http.MethodGet {
			t.Fatal("discovery performed a write")
		}
		switch req.URL.String() {
		case githubResourceMetadataURL:
			return resource
		case githubIssuerMetadataURL:
			return issuer
		default:
			t.Fatal("followed an untrusted discovery URL")
		}
		return ""
	})
	challenge := githubTestChallenge()
	for _, target := range []string{"https://example.test/mcp/", "https://api.githubcopilot.com.example.test/mcp/", "https://api.githubcopilot.com:8443/mcp/", githubMCPURL + "readonly", strings.TrimSuffix(githubMCPURL, "/")} {
		if match, err := p.Match(ctx, target, challenge); match || err != nil || requests != 0 {
			t.Fatal("untrusted resource selected known GitHub client")
		}
	}
	wrong := http.Header{}
	wrong.Set("WWW-Authenticate", `Bearer resource_metadata="https://example.test/meta"`)
	if _, err := p.Match(ctx, githubMCPURL, wrong); err == nil || requests != 0 {
		t.Fatal("followed foreign metadata challenge")
	}
	if match, err := p.Match(ctx, githubMCPURL, challenge); err != nil || !match || requests != 2 {
		t.Fatalf("expected verified GitHub discovery: %v", err)
	}
	for _, tc := range []struct {
		name, field string
		resource    bool
	}{
		{"resource", githubMCPURL, true},
		{"server", githubIssuer, true},
		{"issuer", githubIssuer, false},
		{"device endpoint", githubDeviceURL, false},
		{"token endpoint", githubTokenURL, false},
		{"missing grant", githubDeviceGrant, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource, issuer = testGitHubResource, testGitHubIssuer
			doc := &issuer
			if tc.resource {
				doc = &resource
			}
			*doc = strings.Replace(*doc, tc.field, "https://example.test/untrusted", 1)
			if _, err := p.Match(ctx, githubMCPURL, challenge); err == nil {
				t.Fatal("accepted inconsistent GitHub discovery")
			}
		})
	}
	resource = testGitHubResource
	issuer = strings.TrimSuffix(testGitHubIssuer, "}") + `,"registration_endpoint":"https://github.com/register"}`
	if match, err := p.Match(ctx, githubMCPURL, challenge); match || err != nil {
		t.Fatal("device grant displaced dynamic registration")
	}
}

func TestGitHubDeviceAuthorizationAndPublicRefresh(t *testing.T) {
	ctx := t.Context()
	step := 0
	p := githubTestProvider(t, func(req *http.Request) string {
		step++
		if req.Method != http.MethodPost || req.ParseForm() != nil {
			t.Fatal("missing form POST")
		}
		form := url.Values{"client_id": {"test-app"}}
		endpoint := githubTokenURL
		reply := testGitHubToken
		switch step {
		case 1:
			endpoint = githubDeviceURL
			form.Set("scope", "offline_access")
			reply = testGitHubCode
		case 2:
			form.Set("grant_type", githubDeviceGrant)
			form.Set("device_code", "private-code")
		case 3:
			form.Set("grant_type", "refresh_token")
			form.Set("refresh_token", "private-refresh")
			reply = strings.ReplaceAll(reply, "private-", "rotated-")
		default:
			t.Fatal("extra authorization call")
		}
		if req.URL.String() != endpoint || !reflect.DeepEqual(form, req.PostForm) {
			t.Fatal("unexpected endpoint or public-client form")
		}
		return reply
	})
	code, err := p.Start(ctx)
	if err != nil || code.UserCode != "ABCD-1234" || code.VerificationURI != githubVerificationURL || code.ExpiresIn <= 0 || code.ExpiresIn > 15*time.Minute || code.Interval != 7*time.Second {
		t.Fatalf("invalid device challenge: %v", err)
	}
	raw, err := json.Marshal(code)
	if err != nil || strings.Contains(string(raw), "private-code") {
		t.Fatal("device code reached JSON")
	}
	token, status, _, err := p.Poll(ctx, code.DeviceCode)
	if err != nil || status != "success" || !token.Valid() || token.AccessToken != "private-access" || token.RefreshToken != "private-refresh" || token.Expiry.IsZero() {
		t.Fatalf("invalid device token: %v", err)
	}
	config := p.Config()
	if config.ClientSecret != "" || config.Endpoint.AuthStyle != oauth2.AuthStyleInParams {
		t.Fatal("GitHub refresh requires a public client")
	}
	token.Expiry = time.Now().Add(-time.Minute)
	rotated, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, p.client), token).Token()
	if err != nil || rotated.AccessToken != "rotated-access" || rotated.RefreshToken != "rotated-refresh" || step != 3 {
		t.Fatalf("invalid refresh: %v", err)
	}
}

func TestGitHubDevicePollingOutcomes(t *testing.T) {
	for _, tc := range []struct {
		body, status string
		interval     time.Duration
	}{
		{`{"error":"authorization_pending"}`, "pending", 0},
		{`{"error":"slow_down","interval":12}`, "slow_down", 12 * time.Second},
		{`{"error":"access_denied"}`, "denied", 0},
		{`{"error":"expired_token"}`, "expired", 0},
		{`{"error":"unavailable","error_description":"private-code"}`, "failed", 0},
		{`{"access_token":"private-code","token_type":"bearer"}`, "failed", 0},
		{`{"interval":-1,"error":"slow_down"}`, "failed", 0},
	} {
		p := githubTestProvider(t, func(*http.Request) string { return tc.body })
		token, status, interval, err := p.Poll(t.Context(), "private-code")
		if token != nil || status != tc.status || interval != tc.interval || (err != nil) != (status == "failed") || (err != nil && strings.Contains(err.Error(), "private-code")) {
			t.Fatalf("incorrect poll result for %s", tc.status)
		}
	}
}

func TestGitHubDeviceRejectsInvalidResponsesAndRedirects(t *testing.T) {
	ctx := t.Context()
	for _, body := range []string{
		strings.Replace(testGitHubCode, githubVerificationURL, "https://example.test/login", 1),
		strings.Replace(testGitHubCode, "ABCD-1234", "private-code", 1),
		strings.Replace(testGitHubCode, "900", "-1", 1),
		strings.Repeat(" ", 1<<17) + testGitHubCode,
	} {
		p := githubTestProvider(t, func(*http.Request) string { return body })
		if _, err := p.Start(ctx); err == nil || strings.Contains(err.Error(), "private-code") {
			t.Fatal("unsafe device authorization response")
		}
	}
	p := githubTestProvider(t, func(*http.Request) string { t.Fatal("used missing public client ID"); return "" })
	p.clientID = ""
	if _, err := p.Start(ctx); err == nil {
		t.Fatal("started without a client ID")
	}
	p.clientID = "test-app"
	calls := 0
	p.client.Transport = oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host == "example.test" {
			t.Fatal("followed a credential redirect")
		}
		resp := githubTestResponse(req, "private-code")
		resp.StatusCode = http.StatusTemporaryRedirect
		resp.Header.Set("Location", "https://example.test/other")
		return resp, nil
	})
	if _, err := p.Match(ctx, githubMCPURL, githubTestChallenge()); err == nil {
		t.Fatal("accepted discovery redirect")
	}
	if _, err := p.Start(ctx); err == nil {
		t.Fatal("accepted device redirect")
	}
	if _, _, _, err := p.Poll(ctx, "private-code"); err == nil || calls != 3 {
		t.Fatal("accepted token redirect")
	}
	p.client.Transport = oauthTransportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("private-code") })
	if _, _, _, err := p.Poll(ctx, "private-code"); err == nil || strings.Contains(err.Error(), "private-code") {
		t.Fatal("transport error leaked")
	}
}
