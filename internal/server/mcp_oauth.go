package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const oauthCallbackPath = "/api/mcp/oauth/callback"

var errMCPOAuth = errors.New("MCP sign-in is required. Open Settings to reconnect.")

type mcpOAuthFlow struct {
	reply chan *auth.AuthorizationResult
	done  chan error
}

type mcpSignInStart struct {
	URL             string     `json:"url,omitempty"`
	FlowID          string     `json:"flowId,omitempty"`
	UserCode        string     `json:"userCode,omitempty"`
	VerificationURI string     `json:"verificationUri,omitempty"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
	InstallURL      string     `json:"installUrl,omitempty"`
}

// MCPOAuth signs in to HTTP MCP servers with the standard authorization-code
// flow with PKCE and dynamic client registration (the SDK's handler), then
// refreshes the stored token for agent sessions.
type MCPOAuth struct {
	database    *store.Store
	origin      string
	client      *http.Client
	flowsMu     sync.Mutex
	flows       map[string]mcpOAuthFlow
	credentials sync.Map // each server's *sync.Mutex, see lock
	devicesMu   sync.Mutex
	devices     map[string]*mcpDeviceFlow
}

func NewMCPOAuth(database *store.Store, origin string) *MCPOAuth {
	return &MCPOAuth{database: database, origin: strings.TrimRight(origin, "/"), client: http.DefaultClient,
		flows: map[string]mcpOAuthFlow{}, devices: map[string]*mcpDeviceFlow{}}
}

// lock lets one request at a time read or change a server's sign-in. A
// refresh can take long, and the other servers don't wait for it.
func (o *MCPOAuth) lock(id string) (unlock func()) {
	mu, _ := o.credentials.LoadOrStore(id, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

func (s *Server) mcpOAuthSignIn(w http.ResponseWriter, r *http.Request) {
	var input idInput
	if !decodeBody(w, r, &input) {
		return
	}
	start, err := s.MCPOAuth.signIn(r.Context(), input.ID)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		s.writeStoreError(w, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, start)
}

func (s *Server) mcpOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if err := s.MCPOAuth.callback(r); err != nil {
		http.Error(w, "Sign-in could not be completed. Return to Slop Machine Settings and try again.", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/#settings", http.StatusSeeOther)
}

// signIn asks the server for its OAuth challenge and starts the SDK's flow.
// It returns the authorization URL for the browser; the flow finishes when
// the callback delivers the code.
func (o *MCPOAuth) signIn(request context.Context, id string) (mcpSignInStart, error) {
	target, _, err := o.database.MCPServerForOAuth(request, id)
	if err != nil {
		return mcpSignInStart{}, err
	}
	if target == "" {
		return mcpSignInStart{}, errors.New("Sign-in requires an HTTP MCP server with no static headers.")
	}
	if target == githubMCPURL {
		return o.startDevice(request, id)
	}
	probe, err := http.NewRequestWithContext(request, http.MethodPost, target, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"Slop Machine","version":"1"}}}`))
	if err != nil {
		return mcpSignInStart{}, err
	}
	probe.Header.Set("Content-Type", "application/json")
	probe.Header.Set("Accept", "application/json, text/event-stream")
	response, err := o.client.Do(probe)
	if err != nil {
		return mcpSignInStart{}, errors.New("Could not reach the MCP endpoint for sign-in.")
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return mcpSignInStart{}, errors.New("The MCP endpoint did not request OAuth sign-in.")
	}
	flowCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	start := make(chan string, 1)
	done := make(chan error, 1)
	redirect := o.origin + oauthCallbackPath
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		RedirectURL: redirect, Client: o.client, RequestRefreshToken: true,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "Slop Machine", RedirectURIs: []string{redirect}, GrantTypes: []string{"authorization_code", "refresh_token"},
			ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "none",
		}},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			authorization, err := url.Parse(args.URL)
			if err != nil {
				return nil, err
			}
			state := authorization.Query().Get("state")
			reply := make(chan *auth.AuthorizationResult, 1)
			o.flowsMu.Lock()
			o.flows[state] = mcpOAuthFlow{reply: reply, done: done}
			o.flowsMu.Unlock()
			defer func() { o.flowsMu.Lock(); delete(o.flows, state); o.flowsMu.Unlock() }()
			start <- args.URL
			select {
			case result := <-reply:
				return result, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		NewTokenSource: func(ctx context.Context, config *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			defer o.lock(id)()
			err := o.database.SaveMCPOAuth(flowCtx, id, target, &store.MCPOAuthCredentials{Config: *config, Token: *token})
			return oauth2.StaticTokenSource(token), err
		},
	})
	if err != nil {
		cancel()
		return mcpSignInStart{}, err
	}
	go func() {
		defer cancel()
		done <- handler.Authorize(flowCtx, probe.WithContext(flowCtx), &http.Response{StatusCode: http.StatusUnauthorized, Header: response.Header, Body: io.NopCloser(strings.NewReader(""))})
	}()
	select {
	case next := <-start:
		return mcpSignInStart{URL: next}, nil
	case err := <-done:
		return mcpSignInStart{}, errors.Join(errors.New("Could not start OAuth. The server must offer discovery and dynamic client registration."), err)
	}
}

func (o *MCPOAuth) callback(r *http.Request) error {
	query := r.URL.Query()
	o.flowsMu.Lock()
	flow, ok := o.flows[query.Get("state")]
	delete(o.flows, query.Get("state"))
	o.flowsMu.Unlock()
	if !ok || query.Get("code") == "" {
		return errMCPOAuth
	}
	flow.reply <- &auth.AuthorizationResult{Code: query.Get("code"), State: query.Get("state"), Iss: query.Get("iss")}
	select {
	case err := <-flow.done:
		return err
	case <-r.Context().Done():
		return r.Context().Err()
	}
}

type oauthTransportFunc func(*http.Request) (*http.Response, error)

func (f oauthTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// HTTPClient adds the stored OAuth token to an upstream's requests. A server
// with no stored token is used anonymously unless it requires sign-in.
func (o *MCPOAuth) HTTPClient(ctx context.Context, id string, upstream mcpproxy.Upstream) (*http.Client, error) {
	if upstream.URL == "" || len(upstream.Headers) != 0 {
		return nil, nil
	}
	return &http.Client{Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		token, err := o.refresh(req.Context(), id, upstream.URL)
		if err != nil {
			return nil, err
		}
		if token == nil {
			if upstream.RequireOAuth {
				return nil, errMCPOAuth
			}
			return transport(o.client).RoundTrip(req)
		}
		out := req.Clone(req.Context())
		token.SetAuthHeader(out)
		resp, err := transport(o.client).RoundTrip(out)
		if err == nil && resp.StatusCode == http.StatusUnauthorized {
			o.requireSignIn(req.Context(), id, upstream.URL)
		}
		return resp, err
	})}, nil
}

func transport(client *http.Client) http.RoundTripper {
	if client.Transport != nil {
		return client.Transport
	}
	return http.DefaultTransport
}

// refresh returns the stored token, refreshing and saving it when it has
// expired. Only a refusal asks the operator to sign in again: no refresh
// token, or the token endpoint's OAuth error or 401. Any other failure, such
// as a dropped connection, keeps the token, and the next request tries again.
func (o *MCPOAuth) refresh(ctx context.Context, id, target string) (*oauth2.Token, error) {
	defer o.lock(id)()
	credentials, err := o.database.MCPOAuthCredentials(ctx, id, target)
	if err != nil || credentials == nil {
		return nil, err
	}
	if credentials.Token.Valid() {
		return &credentials.Token, nil
	}
	// The server's other requests wait for this one.
	exchange, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	token, err := credentials.Config.TokenSource(context.WithValue(exchange, oauth2.HTTPClient, o.client), &credentials.Token).Token()
	if err != nil {
		var refused *oauth2.RetrieveError
		if credentials.Token.RefreshToken == "" || errors.As(err, &refused) && (refused.ErrorCode != "" || refused.Response.StatusCode == http.StatusUnauthorized) {
			o.markSignIn(ctx, id, target)
			return nil, errMCPOAuth
		}
		return nil, err
	}
	credentials.Token = *token
	return token, o.database.SaveMCPOAuth(ctx, id, target, credentials)
}

func (o *MCPOAuth) requireSignIn(ctx context.Context, id, target string) {
	defer o.lock(id)()
	o.markSignIn(ctx, id, target)
}

func (o *MCPOAuth) markSignIn(ctx context.Context, id, target string) {
	_, revision, err := o.database.MCPServerForOAuth(ctx, id)
	if err != nil || o.database.SaveMCPOAuth(ctx, id, target, nil) != nil {
		return
	}
	_, _ = o.database.SendAppMessage(ctx, store.AppMessageInput{ChannelID: store.ShopID, ClientID: "mcp-signin-" + id + "-" + revision,
		Title: "MCP sign-in required", Text: "MCP sign-in required. Open MCP servers in Settings to reconnect.", MentionOperator: true})
}
