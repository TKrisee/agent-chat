package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"github.com/TKrisee/agent-chat/internal/store"
	"golang.org/x/oauth2"
)

type fakeDeviceSignIn struct {
	poll func(context.Context, string) (*oauth2.Token, string, time.Duration, error)
}

func (fakeDeviceSignIn) Match(_ context.Context, target string, _ http.Header) (bool, error) {
	return target == githubMCPURL, nil
}

func (fakeDeviceSignIn) Config() oauth2.Config {
	return oauth2.Config{ClientID: "test-client", Endpoint: oauth2.Endpoint{
		TokenURL: githubTokenURL, AuthStyle: oauth2.AuthStyleInParams,
	}}
}

func (fakeDeviceSignIn) Start(context.Context) (deviceAuthorization, error) {
	return deviceAuthorization{DeviceCode: "internal-device", UserCode: "ABCD-1234", VerificationURI: githubVerificationURL,
		Interval: time.Millisecond, ExpiresIn: time.Minute}, nil
}

func (f fakeDeviceSignIn) Poll(ctx context.Context, code string) (*oauth2.Token, string, time.Duration, error) {
	return f.poll(ctx, code)
}

func TestMCPDeviceSignInHandlers(t *testing.T) {
	for _, outcome := range []string{"signed_in", "denied", "expired", "canceled", "edited"} {
		t.Run(outcome, func(t *testing.T) {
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
			const host = "127.0.0.1:8412"
			const origin = "http://" + host
			h, err := New(db, host, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			oauth := NewMCPOAuth(db, origin)
			defer oauth.Close()
			h.SetMCPOAuth(oauth)

			polling, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			oauth.device = fakeDeviceSignIn{poll: func(ctx context.Context, code string) (*oauth2.Token, string, time.Duration, error) {
				defer close(completed)
				if code != "internal-device" {
					return nil, "failed", 0, nil
				}
				close(polling)
				select {
				case <-release:
				case <-ctx.Done():
				}
				if outcome == "denied" || outcome == "expired" {
					return nil, outcome, 0, nil
				}
				// Return success even after cancellation to verify the app fences the save.
				return &oauth2.Token{AccessToken: "fixture-token", Expiry: time.Now().Add(time.Hour)}, "success", 0, nil
			}}
			oauth.discovery = &http.Client{Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": {"Bearer"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			})}
			cookie := strings.Repeat("a", 64)
			if err := db.SaveBrowserSession(ctx, sha256.Sum256([]byte(cookie)), time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			request := func(method, path, body string, authenticated bool) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, origin+path, strings.NewReader(body))
				req.Header.Set("Origin", origin)
				req.Header.Set("Content-Type", "application/json")
				if authenticated {
					req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
				}
				response := httptest.NewRecorder()
				h.ServeHTTP(response, req)
				return response
			}
			const route = "/api/mcp/servers/signin"
			input := `{"id":"` + id + `"}`
			if response := request(http.MethodPost, route, input, false); response.Code != http.StatusUnauthorized {
				t.Fatal("unauthenticated sign-in accepted")
			}
			response := request(http.MethodPost, route, input, true)
			var start mcpSignInStart
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
				json.Unmarshal(response.Body.Bytes(), &start) != nil || start.Status != "pending" ||
				start.UserCode != "ABCD-1234" || start.VerificationURI != githubVerificationURL || len(start.FlowID) != 32 ||
				start.ExpiresAt == nil || start.InstallURL != githubMCPInstallURL || start.URL != "" ||
				strings.Contains(response.Body.String(), "internal-device") {
				t.Fatal("invalid device start response")
			}
			statusPath := route + "/status?flowId=" + start.FlowID
			if response := request(http.MethodGet, statusPath, "", false); response.Code != http.StatusUnauthorized {
				t.Fatal("unauthenticated device status accepted")
			}
			select {
			case <-polling:
			case <-time.After(2 * time.Second):
				t.Fatal("device poll did not start")
			}
			want := outcome
			switch outcome {
			case "canceled":
				response := request(http.MethodPost, route+"/cancel", `{"flowId":"`+start.FlowID+`"}`, true)
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"canceled"`) {
					t.Fatal("cancel did not acknowledge")
				}
			case "edited":
				_, err := db.SaveMCPServers(ctx, id, map[string]store.MCPEdit{"fixture": {URL: "https://other.example.test/mcp"}})
				if err != nil {
					t.Fatal(err)
				}
				want = "canceled"
			}
			close(release)
			select {
			case <-completed:
			case <-time.After(2 * time.Second):
				t.Fatal("device poll did not return")
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				status := request(http.MethodGet, statusPath, "", true)
				if status.Code == http.StatusOK && status.Header().Get("Cache-Control") == "no-store" &&
					strings.Contains(status.Body.String(), `"`+want+`"`) && !strings.Contains(status.Body.String(), "fixture-token") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("did not observe status %q", want)
				}
				time.Sleep(5 * time.Millisecond)
			}
			stored, err := db.MCPOAuthCredentials(ctx, id, githubMCPURL)
			if err != nil || (stored != nil) != (outcome == "signed_in") {
				t.Fatal("device credential persisted without current approval")
			}
			registry := request(http.MethodGet, "/api/mcp/servers", "", true)
			var listing struct{ Servers []store.MCPDescriptor }
			if registry.Code != http.StatusOK || json.Unmarshal(registry.Body.Bytes(), &listing) != nil || len(listing.Servers) != 1 {
				t.Fatal("could not read MCP registry")
			}
			var wantInstallURL string
			if outcome == "signed_in" {
				wantInstallURL = githubMCPInstallURL
			}
			if listing.Servers[0].InstallURL != wantInstallURL || strings.Contains(registry.Body.String(), store.MCPOAuthGitHubDevice) {
				t.Fatal("registry install link was not scoped to the signed-in GitHub device record")
			}
		})
	}
}

func TestMCPDeviceSignInWithoutClientID(t *testing.T) {
	oauth := NewMCPOAuth(nil, "http://127.0.0.1:8412")
	defer oauth.Close()
	oauth.device = githubDeviceProvider{client: &http.Client{Transport: oauthTransportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("sent a device-code request without a client ID")
		return nil, nil
	})}}
	start, err := oauth.startDevice(t.Context(), "fixture", "revision", githubMCPURL)
	if err == nil || err.Error() != "GitHub sign-in is unavailable in this build." || start.FlowID != "" || len(oauth.devices) != 0 {
		t.Fatal("missing client ID did not fail before allocating a flow")
	}
}
