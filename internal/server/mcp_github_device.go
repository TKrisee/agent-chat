package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const (
	githubDeviceClientID      = "Iv23liOfDDI9Lhfb9maF" // Public GitHub App client ID.
	githubMCPURL              = "https://api.githubcopilot.com/mcp/"
	githubResourceMetadataURL = "https://api.githubcopilot.com/.well-known/oauth-protected-resource/mcp/"
	githubIssuer              = "https://github.com/login/oauth"
	githubIssuerMetadataURL   = "https://github.com/.well-known/oauth-authorization-server/login/oauth"
	githubDeviceURL           = "https://github.com/login/device/code"
	githubTokenURL            = "https://github.com/login/oauth/access_token"
	githubVerificationURL     = "https://github.com/login/device"
	githubDeviceGrant         = "urn:ietf:params:oauth:grant-type:device_code"
)

var (
	errGitHubDevice    = errors.New("Could not complete GitHub sign-in. Please try again.")
	errGitHubDiscovery = errors.New("Could not verify GitHub MCP sign-in settings.")
	githubUserCode     = regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)
)

type githubDeviceProvider struct {
	client   *http.Client
	clientID string
}

type deviceAuthorization struct {
	DeviceCode      string `json:"-"`
	UserCode        string
	VerificationURI string
	ExpiresIn       time.Duration
	Interval        time.Duration
}

// Match reserves the known client for one exact resource. Discovery confirms
// the pinned endpoints, never supplies destinations for outgoing credentials.
func (p githubDeviceProvider) Match(ctx context.Context, target string, challenge http.Header) (bool, error) {
	if target != githubMCPURL {
		return false, nil
	}
	challenges, err := oauthex.ParseWWWAuthenticate(challenge.Values("WWW-Authenticate"))
	if err != nil {
		return true, errGitHubDiscovery
	}
	found := false
	for _, c := range challenges {
		if c.Scheme == "bearer" {
			if found || c.Params["resource_metadata"] != githubResourceMetadataURL {
				return true, errGitHubDiscovery
			}
			found = true
		}
	}
	var resource struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	if !found || p.request(ctx, githubResourceMetadataURL, nil, &resource) != nil ||
		resource.Resource != target || len(resource.Servers) != 1 || resource.Servers[0] != githubIssuer {
		return true, errGitHubDiscovery
	}
	var issuer struct {
		Issuer       string   `json:"issuer"`
		Device       string   `json:"device_authorization_endpoint"`
		Token        string   `json:"token_endpoint"`
		Grants       []string `json:"grant_types_supported"`
		Registration string   `json:"registration_endpoint"`
	}
	if p.request(ctx, githubIssuerMetadataURL, nil, &issuer) != nil || issuer.Issuer != githubIssuer ||
		issuer.Device != githubDeviceURL || issuer.Token != githubTokenURL || !slices.Contains(issuer.Grants, githubDeviceGrant) {
		return true, errGitHubDiscovery
	}
	if issuer.Registration != "" {
		return false, nil // The standard dynamic registration flow takes priority.
	}
	return true, nil
}

func (p githubDeviceProvider) Config() oauth2.Config {
	return oauth2.Config{
		ClientID: p.clientID,
		Endpoint: oauth2.Endpoint{DeviceAuthURL: githubDeviceURL, TokenURL: githubTokenURL, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   []string{"offline_access"},
	}
}

func (p githubDeviceProvider) Start(ctx context.Context) (deviceAuthorization, error) {
	if p.clientID == "" {
		return deviceAuthorization{}, errors.New("GitHub sign-in is unavailable in this build.")
	}
	form := url.Values{"client_id": {p.clientID}, "scope": {"offline_access"}}
	var reply struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int64  `json:"expires_in"`
		Interval        int64  `json:"interval"`
		Error           string `json:"error"`
	}
	started := time.Now()
	if p.request(ctx, githubDeviceURL, form, &reply) != nil || reply.Error != "" || reply.DeviceCode == "" ||
		!githubUserCode.MatchString(reply.UserCode) || reply.VerificationURI != githubVerificationURL ||
		reply.ExpiresIn <= 0 || reply.ExpiresIn > 3600 || reply.Interval < 0 || reply.Interval > reply.ExpiresIn {
		return deviceAuthorization{}, errGitHubDevice
	}
	if reply.Interval == 0 {
		reply.Interval = 5
	}
	remaining := time.Duration(reply.ExpiresIn)*time.Second - time.Since(started)
	if remaining <= 0 {
		return deviceAuthorization{}, errGitHubDevice
	}
	return deviceAuthorization{DeviceCode: reply.DeviceCode, UserCode: reply.UserCode, VerificationURI: githubVerificationURL,
		ExpiresIn: remaining, Interval: time.Duration(reply.Interval) * time.Second}, nil
}

// Poll performs one exchange. The flow owner schedules the next attempt and
// increases the minimum interval by five seconds on each slow_down.
func (p githubDeviceProvider) Poll(ctx context.Context, deviceCode string) (*oauth2.Token, string, time.Duration, error) {
	if p.clientID == "" || deviceCode == "" {
		return nil, "failed", 0, errGitHubDevice
	}
	form := url.Values{"client_id": {p.clientID}, "device_code": {deviceCode}, "grant_type": {githubDeviceGrant}}
	var reply struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
		Interval     int64  `json:"interval"`
		Error        string `json:"error"`
	}
	started := time.Now()
	if p.request(ctx, githubTokenURL, form, &reply) != nil || reply.Interval < 0 || reply.Interval > 3600 {
		return nil, "failed", 0, errGitHubDevice
	}
	interval := time.Duration(reply.Interval) * time.Second
	switch reply.Error {
	case "authorization_pending":
		return nil, "pending", interval, nil
	case "slow_down":
		return nil, "slow_down", interval, nil
	case "access_denied":
		return nil, "denied", 0, nil
	case "expired_token", "bad_verification_code", "incorrect_device_code":
		return nil, "expired", 0, nil
	case "":
		if reply.AccessToken != "" && reply.RefreshToken != "" && strings.EqualFold(reply.TokenType, "bearer") && reply.ExpiresIn > 0 && reply.ExpiresIn <= 86400 {
			token := &oauth2.Token{AccessToken: reply.AccessToken, RefreshToken: reply.RefreshToken, TokenType: "Bearer", Expiry: started.Add(time.Duration(reply.ExpiresIn) * time.Second)}
			return token, "success", 0, nil
		}
	}
	return nil, "failed", 0, errGitHubDevice
}

// The discovery client enforces public HTTPS. Keep its transport and timeout,
// disable cookies and redirects, and never surface a provider body or URL error.
func (p githubDeviceProvider) request(ctx context.Context, endpoint string, form url.Values, dest any) error {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil || p.client == nil {
		return errGitHubDevice
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := &http.Client{Transport: p.client.Transport, Timeout: p.client.Timeout, CheckRedirect: rejectOAuthRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return errGitHubDevice
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errGitHubDevice
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit || json.Unmarshal(raw, dest) != nil {
		return errGitHubDevice
	}
	return nil
}
