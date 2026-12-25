package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/credential/credentialtest"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestGitHubDeviceSignInStoresTokenAndRefreshes(t *testing.T) {
	db := openStore(t, credential.New(credentialtest.New(), t.TempDir()))
	ctx := t.Context()
	rows, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"github": {URL: githubMCPURL}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("set registry: %v", err)
	}
	o := NewMCPOAuth(db, "http://127.0.0.1:8412")
	defer o.Close()
	tokens := 0
	var refusal func(*http.Request) (*http.Response, error)
	o.client = &http.Client{Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		code, body := 200, ""
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		switch req.URL.String() {
		case githubMCPURL:
			code = 401
		case "https://github.com/login/device/code":
			body = `{"device_code":"device-1","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`
		case "https://github.com/login/oauth/access_token":
			if refusal != nil {
				return refusal(req)
			}
			tokens++
			if tokens == 1 && req.Form.Get("device_code") != "device-1" || tokens == 2 && req.Form.Get("refresh_token") != "refresh-1" {
				return nil, fmt.Errorf("unexpected token request %d: %v", tokens, req.Form)
			}
			body = fmt.Sprintf(`{"access_token":"ghu_%d","refresh_token":"refresh-%d","token_type":"bearer","expires_in":5}`, tokens, tokens)
		default:
			return nil, fmt.Errorf("unexpected endpoint %s", req.URL)
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	start, err := o.signIn(ctx, rows[0].ID)
	if err != nil || start.UserCode != "ABCD-1234" || start.VerificationURI != "https://github.com/login/device" || start.FlowID == "" ||
		start.ExpiresAt == nil || start.InstallURL != githubMCPInstallURL {
		t.Fatalf("device code not shown: %+v %v", start, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for status := "pending"; status == "pending"; {
		if time.Now().After(deadline) {
			t.Fatal("device sign-in did not finish")
		}
		time.Sleep(50 * time.Millisecond)
		o.devicesMu.Lock()
		status = o.devices[start.FlowID].status
		o.devicesMu.Unlock()
		if status != "pending" && status != "signed_in" {
			t.Fatalf("device sign-in ended as %s", status)
		}
	}
	if id, err := db.MCPSignedInServer(ctx, githubMCPURL); err != nil || id != rows[0].ID {
		t.Fatalf("device token not stored for pull requests: %v", err)
	}
	status := httptest.NewRecorder()
	(&Server{Config: Config{MCPOAuth: o}}).writeDeviceStatus(status, start.FlowID, false)
	if status.Body.String() != `{"status":"signed_in"}`+"\n" {
		t.Fatalf("sign-in status is not {status}: %s", status.Body)
	}
	token, err := o.refresh(ctx, rows[0].ID, githubMCPURL)
	if err != nil || token.AccessToken != "ghu_2" || tokens != 2 {
		t.Fatalf("refresh token not used: %+v %v", token, err)
	}

	// A dropped connection keeps the sign-in; the next request tries again.
	refusal = func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset by peer") }
	if _, err := o.refresh(ctx, rows[0].ID, githubMCPURL); err == nil || errors.Is(err, errMCPOAuth) {
		t.Fatalf("a network error was taken for a refusal: %v", err)
	}
	if saved, err := db.MCPOAuthCredentials(ctx, rows[0].ID, githubMCPURL); err != nil || saved == nil || saved.Token.RefreshToken != "refresh-2" {
		t.Fatalf("a network error dropped the sign-in: %+v %v", saved, err)
	}
	// The token endpoint's refusal asks the operator to sign in again.
	refusal = func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Request: req}, nil
	}
	if _, err := o.refresh(ctx, rows[0].ID, githubMCPURL); !errors.Is(err, errMCPOAuth) {
		t.Fatalf("a refused refresh did not ask for sign-in: %v", err)
	}
	if saved, err := db.MCPOAuthCredentials(ctx, rows[0].ID, githubMCPURL); !errors.Is(err, store.ErrMCPSignInRequired) || saved != nil {
		t.Fatalf("a refused refresh kept the sign-in: %+v %v", saved, err)
	}
}
