package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const oauthCallbackPath = "/api/mcp/oauth/callback"

var errMCPOAuth = errors.New("MCP sign-in is required. Open Settings to reconnect.")

type mcpOAuthFlow struct {
	id      string
	reply   chan *auth.AuthorizationResult
	done    chan error
	expires time.Time
}

type MCPOAuth struct {
	database      *store.Store
	origin        string
	flowsMu       sync.Mutex
	flows         map[string]*mcpOAuthFlow
	credentialsMu sync.Mutex
	discovery     *http.Client
	device        deviceProvider
	devicesMu     sync.Mutex
	devices       map[string]*mcpDeviceFlow
	devicesClosed bool
	devicesWG     sync.WaitGroup
}

func NewMCPOAuth(database *store.Store, origin string) *MCPOAuth {
	client := oauthDiscoveryClient()
	return &MCPOAuth{database: database, origin: strings.TrimRight(origin, "/"), flows: map[string]*mcpOAuthFlow{}, discovery: client, device: githubDeviceProvider{client: client, clientID: githubDeviceClientID}, devices: map[string]*mcpDeviceFlow{}}
}

func (s *Server) SetMCPOAuth(oauth *MCPOAuth) { s.mcpOAuth = oauth }

func (s *Server) mcpOAuthSignIn(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	if s.mcpOAuth == nil {
		s.writeStoreError(w, store.ErrUnsupported)
		return
	}
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	start, err := s.mcpOAuth.signIn(r.Context(), input.ID)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		writeError(w, http.StatusServiceUnavailable, mcpCredentialsLocked)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, start)
}

func (s *Server) mcpOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	err := errMCPOAuth
	if s.mcpOAuth != nil {
		err = s.mcpOAuth.callback(r)
	}
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		http.Error(w, mcpCredentialsLocked, http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		http.Error(w, "Sign-in could not be completed. Return to Agent Chat Settings and try again.", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/#settings", http.StatusSeeOther)
}

func (o *MCPOAuth) signIn(request context.Context, id string) (mcpSignInStart, error) {
	server, revision, err := o.database.MCPServerForOAuth(request, id)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		return mcpSignInStart{}, err
	}
	if err != nil || server.URL == "" || len(server.Headers) != 0 {
		return mcpSignInStart{}, errors.New("Sign-in requires an HTTP MCP server with no static headers.")
	}
	origin, err := url.Parse(o.origin)
	if err != nil || origin.Scheme != "http" || (origin.Hostname() != "127.0.0.1" && origin.Hostname() != "localhost" && origin.Hostname() != "::1") || origin.Port() == "" || origin.Path != "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
		return mcpSignInStart{}, errors.New("The local callback address is unavailable.")
	}
	if !publicOAuthURL(server.URL) {
		return mcpSignInStart{}, errors.New("OAuth requires a public HTTPS MCP endpoint.")
	}
	client := o.discovery
	initialCtx, cancelInitial := context.WithTimeout(request, 18*time.Second)
	defer cancelInitial()
	probe, err := http.NewRequestWithContext(initialCtx, http.MethodPost, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"Agent Chat","version":"1"}}}`))
	if err != nil {
		return mcpSignInStart{}, errMCPOAuth
	}
	probe.Header.Set("Content-Type", "application/json")
	probe.Header.Set("Accept", "application/json, text/event-stream")
	response, err := client.Do(probe)
	if err != nil {
		return mcpSignInStart{}, errors.New("Could not reach the MCP endpoint for sign-in.")
	}
	challenge := response.Header.Clone()
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || !hasMCPBearerChallenge(challenge) {
		return mcpSignInStart{}, errors.New("The MCP endpoint did not request OAuth sign-in.")
	}
	if o.device != nil && server.URL == githubMCPURL {
		match, err := o.device.Match(initialCtx, server.URL, challenge)
		if err != nil {
			return mcpSignInStart{}, errors.New("Could not verify GitHub MCP sign-in settings.")
		}
		if match {
			return o.startDevice(initialCtx, id, revision, server.URL)
		}
	}
	o.cancelDeviceForServer(id)
	flow := &mcpOAuthFlow{id: id, reply: make(chan *auth.AuthorizationResult, 1), done: make(chan error, 1), expires: time.Now().Add(5 * time.Minute)}
	flowCtx, cancel := context.WithDeadline(context.Background(), flow.expires)
	start := make(chan string, 1)
	var usedState string
	redirect := o.origin + oauthCallbackPath
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		RedirectURL: redirect, Client: client, RequestRefreshToken: true,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "Agent Chat", RedirectURIs: []string{redirect}, GrantTypes: []string{"authorization_code", "refresh_token"},
			ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "none",
		}},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			url, err := url.Parse(args.URL)
			if err != nil || !publicOAuthURL(args.URL) {
				return nil, errMCPOAuth
			}
			state := url.Query().Get("state")
			if len(state) < 24 || url.Query().Get("redirect_uri") != redirect || url.Query().Get("code_challenge_method") != "S256" {
				return nil, errMCPOAuth
			}
			o.flowsMu.Lock()
			if len(o.flows) >= 24 {
				o.flowsMu.Unlock()
				return nil, errMCPOAuth
			}
			for key, active := range o.flows {
				if active.id == id {
					delete(o.flows, key)
				}
			}
			o.flows[state] = flow
			usedState = state
			o.flowsMu.Unlock()
			start <- args.URL
			select {
			case reply := <-flow.reply:
				if reply.Code == "" {
					return nil, errMCPOAuth
				}
				return reply, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		NewTokenSource: func(ctx context.Context, config *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			o.credentialsMu.Lock()
			defer o.credentialsMu.Unlock()
			if flowCtx.Err() != nil {
				return nil, flowCtx.Err()
			}
			err := o.database.SaveMCPOAuth(flowCtx, id, revision, server.URL, &store.MCPOAuthCredentials{Config: *config, Token: *token})
			return oauth2.StaticTokenSource(token), err
		},
	})
	if err != nil {
		cancel()
		return mcpSignInStart{}, errMCPOAuth
	}
	probe = probe.WithContext(flowCtx)
	go func() {
		defer cancel()
		err := handler.Authorize(flowCtx, probe, &http.Response{StatusCode: http.StatusUnauthorized, Header: challenge, Body: io.NopCloser(strings.NewReader(""))})
		o.flowsMu.Lock()
		if o.flows[usedState] == flow {
			delete(o.flows, usedState)
		}
		o.flowsMu.Unlock()
		flow.done <- err
	}()
	select {
	case next := <-start:
		return mcpSignInStart{URL: next}, nil
	case <-flow.done:
		return mcpSignInStart{}, errors.New("Could not start OAuth. The server must offer compatible discovery and dynamic client registration.")
	case <-initialCtx.Done():
		cancel()
		return mcpSignInStart{}, errors.New("MCP sign-in discovery timed out.")
	}
}

func (o *MCPOAuth) callback(r *http.Request) error {
	origin, err := url.Parse(o.origin)
	if err != nil || r.Host != origin.Host {
		return errMCPOAuth
	}
	query := r.URL.Query()
	if len(query["state"]) != 1 || len(query["code"]) > 1 || len(query["iss"]) > 1 || len(query["error"]) > 1 {
		return errMCPOAuth
	}
	state := query.Get("state")
	o.flowsMu.Lock()
	flow := o.flows[state]
	delete(o.flows, state)
	o.flowsMu.Unlock()
	if flow == nil || !time.Now().Before(flow.expires) {
		return errMCPOAuth
	}
	code := query.Get("code")
	if len(code) > 8192 || query.Get("error") != "" {
		code = ""
	}
	flow.reply <- &auth.AuthorizationResult{Code: code, State: state, Iss: query.Get("iss")}
	if code == "" {
		return errMCPOAuth
	}
	select {
	case err := <-flow.done:
		return err
	case <-r.Context().Done():
		return errMCPOAuth
	case <-time.After(22 * time.Second):
		return errMCPOAuth
	}
}

func hasMCPBearerChallenge(header http.Header) bool {
	challenges, err := oauthex.ParseWWWAuthenticate(header.Values("WWW-Authenticate"))
	if err != nil {
		return false
	}
	for _, challenge := range challenges {
		if strings.EqualFold(challenge.Scheme, "Bearer") {
			return true
		}
	}
	return false
}

func publicOAuthURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicOAuthAddress(ip)
	}
	return true
}

type oauthTransportFunc func(*http.Request) (*http.Response, error)

func (f oauthTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func oauthDiscoveryClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialTLSContext = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, errMCPOAuth
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(addresses) == 0 {
			return nil, errMCPOAuth
		}
		for _, ip := range addresses {
			if !publicOAuthAddress(ip) {
				return nil, errMCPOAuth
			}
		}
		dialer := net.Dialer{Timeout: 8 * time.Second}
		for _, ip := range addresses {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, errMCPOAuth
	}
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: rejectOAuthRedirect, Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		if !publicOAuthURL(req.URL.String()) {
			return nil, errMCPOAuth
		}
		return transport.RoundTrip(req)
	})}
}

func publicOAuthAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("198.18.0.0/15").Contains(ip)
}

func rejectOAuthRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (o *MCPOAuth) HTTPClient(ctx context.Context, id string, upstream mcpproxy.Upstream) (*http.Client, error) {
	if upstream.URL == "" || len(upstream.Headers) != 0 {
		return nil, nil
	}
	server, revision, err := o.database.MCPServerForOAuth(ctx, id)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		return nil, err
	}
	if err != nil || server.URL != upstream.URL || len(server.Headers) != 0 {
		return nil, errMCPOAuth
	}
	secrets := mcpproxy.OAuthSecrets(ctx)
	return &http.Client{CheckRedirect: rejectOAuthRedirect, Transport: oauthTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != server.URL {
			return nil, errMCPOAuth
		}
		token, err := o.refresh(req.Context(), id, revision, server.URL)
		if err != nil {
			return nil, err
		}
		out := req.Clone(req.Context())
		if token != nil {
			if err := secrets.Add(token.AccessToken); err != nil {
				return nil, errMCPOAuth
			}
			token.SetAuthHeader(out)
		}
		transport := http.DefaultTransport
		if token != nil {
			transport = o.discovery.Transport
		}
		resp, err := transport.RoundTrip(out)
		if err == nil && resp.StatusCode == http.StatusUnauthorized && (hasMCPBearerChallenge(resp.Header) || (token != nil && server.URL == githubMCPURL)) {
			o.requireSignIn(req.Context(), id, revision, server.URL, token)
		}
		return resp, err
	})}, nil
}

func (o *MCPOAuth) refresh(ctx context.Context, id, revision, target string) (*oauth2.Token, error) {
	o.credentialsMu.Lock()
	defer o.credentialsMu.Unlock()
	server, currentRevision, err := o.database.MCPServerForOAuth(ctx, id)
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		return nil, err
	}
	if err != nil || server.URL != target || revision != currentRevision {
		return nil, errMCPOAuth
	}
	credentials, err := o.database.MCPOAuthCredentials(ctx, id, target)
	if err != nil || credentials == nil {
		return nil, err
	}
	if credentials.Provider != "" {
		if credentials.Provider != store.MCPOAuthGitHubDevice || target != githubMCPURL || o.device == nil {
			return nil, errMCPOAuth
		}
		config := o.device.Config()
		if config.ClientID == "" || config.ClientID != credentials.Config.ClientID ||
			config.Endpoint.TokenURL != githubTokenURL || config.Endpoint.AuthStyle != oauth2.AuthStyleInParams {
			return nil, errMCPOAuth
		}
		credentials.Config = config
	}
	if credentials.Token.Valid() {
		return &credentials.Token, nil
	}
	token, err := credentials.Config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, o.discovery), &credentials.Token).Token()
	if err != nil {
		var exchange *oauth2.RetrieveError
		if credentials.Token.RefreshToken == "" || (errors.As(err, &exchange) && (exchange.ErrorCode == "invalid_grant" || exchange.ErrorCode == "invalid_client" ||
			(target == githubMCPURL && (exchange.ErrorCode == "bad_refresh_token" || exchange.ErrorCode == "incorrect_client_credentials" || exchange.ErrorCode == "expired_token")))) {
			o.markSignIn(ctx, id, revision, target, credentials.Token.AccessToken)
		}
		return nil, errMCPOAuth
	}
	if credentials.Provider == store.MCPOAuthGitHubDevice &&
		(token.AccessToken == "" || token.AccessToken == credentials.Token.AccessToken ||
			token.RefreshToken == "" || token.RefreshToken == credentials.Token.RefreshToken ||
			!strings.EqualFold(token.TokenType, "Bearer") || !token.Expiry.After(time.Now())) {
		o.markSignIn(ctx, id, revision, target, credentials.Token.AccessToken)
		return nil, errMCPOAuth
	}
	credentials.Token = *token
	if err := o.database.SaveMCPOAuth(ctx, id, revision, target, credentials); err != nil {
		if errors.Is(err, store.ErrMCPCredentialsLocked) {
			return nil, err
		}
		return nil, errMCPOAuth
	}
	return token, nil
}

func (o *MCPOAuth) requireSignIn(ctx context.Context, id, revision, target string, token *oauth2.Token) {
	o.credentialsMu.Lock()
	defer o.credentialsMu.Unlock()
	access := ""
	if token != nil {
		access = token.AccessToken
	}
	o.markSignIn(ctx, id, revision, target, access)
}

func (o *MCPOAuth) markSignIn(ctx context.Context, id, revision, target, access string) {
	current, err := o.database.MCPOAuthCredentials(ctx, id, target)
	if err != nil || (current != nil && current.Token.AccessToken != access) {
		return
	}
	if o.database.SaveMCPOAuth(ctx, id, revision, target, nil) != nil {
		return
	}
	clientID := "mcp-signin-" + id + "-" + revision
	_, _ = o.database.SaveAttention(ctx, store.OperatorID, store.AttentionInput{ChannelID: store.ShopID, ClientID: clientID, Kind: "signin", Title: "MCP sign-in required", Body: "Open MCP servers in Settings to reconnect.", NeedsReply: true})
}
