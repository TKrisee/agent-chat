package server

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"

	"github.com/TKrisee/agent-chat/internal/store"
	"golang.org/x/oauth2"
)

// GitHub's MCP server has no dynamic client registration, so Agent Chat signs
// in through its pre-registered GitHub App with the device flow.
const (
	githubMCPURL         = "https://api.githubcopilot.com/mcp/"
	githubDeviceClientID = "Iv23liOfDDI9Lhfb9maF" // Public GitHub App client ID; no secret ships.
	// Where the operator chooses which repos the GitHub App may reach.
	githubMCPInstallURL = "https://github.com/apps/agent-chat-orchestrator-mcp/installations/new"
)

func githubDeviceConfig() oauth2.Config {
	return oauth2.Config{
		ClientID: githubDeviceClientID,
		Endpoint: oauth2.Endpoint{DeviceAuthURL: "https://github.com/login/device/code",
			TokenURL: "https://github.com/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams},
	}
}

type mcpDeviceFlow struct {
	serverID string
	cancel   context.CancelFunc
	status   string // pending, signed_in, denied, expired, failed, canceled
}

// startDevice asks GitHub for a device code and polls for the token at the
// interval GitHub gives, until the operator enters the code or it expires.
func (o *MCPOAuth) startDevice(ctx context.Context, id string) (mcpSignInStart, error) {
	config := githubDeviceConfig()
	code, err := config.DeviceAuth(context.WithValue(ctx, oauth2.HTTPClient, o.client))
	if err != nil {
		return mcpSignInStart{}, errors.New("Could not start GitHub sign-in.")
	}
	flowID := rand.Text()
	pollCtx, cancel := context.WithDeadline(context.Background(), code.Expiry)
	flow := &mcpDeviceFlow{serverID: id, cancel: cancel, status: "pending"}
	o.devicesMu.Lock()
	o.devices[flowID] = flow
	o.devicesMu.Unlock()
	go func() {
		defer cancel()
		status := "failed"
		token, err := config.DeviceAccessToken(context.WithValue(pollCtx, oauth2.HTTPClient, o.client), code)
		var refused *oauth2.RetrieveError
		switch {
		case errors.As(err, &refused) && refused.ErrorCode == "access_denied":
			status = "denied"
		case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &refused) && refused.ErrorCode == "expired_token":
			status = "expired"
		}
		if err == nil {
			o.credentialsMu.Lock()
			err = o.database.SaveMCPOAuth(pollCtx, id, githubMCPURL, &store.MCPOAuthCredentials{Config: config, Token: *token})
			o.credentialsMu.Unlock()
			if err == nil {
				status = "signed_in"
			}
		}
		o.devicesMu.Lock()
		if flow.status == "pending" {
			flow.status = status
		}
		o.devicesMu.Unlock()
	}()
	expires := code.Expiry.UTC()
	return mcpSignInStart{FlowID: flowID, UserCode: code.UserCode, VerificationURI: code.VerificationURI, ExpiresAt: &expires, InstallURL: githubMCPInstallURL}, nil
}

func (o *MCPOAuth) Close() {
	o.devicesMu.Lock()
	defer o.devicesMu.Unlock()
	for _, flow := range o.devices {
		flow.cancel()
	}
}

func (s *Server) mcpDeviceStatus(w http.ResponseWriter, r *http.Request) {
	s.writeDeviceStatus(w, r.URL.Query().Get("flowId"), false)
}

func (s *Server) mcpDeviceCancel(w http.ResponseWriter, r *http.Request) {
	var input struct {
		FlowID string `json:"flowId"`
	}
	if decodeBody(w, r, &input) {
		s.writeDeviceStatus(w, input.FlowID, true)
	}
}

func (s *Server) writeDeviceStatus(w http.ResponseWriter, flowID string, cancel bool) {
	o := s.MCPOAuth
	o.devicesMu.Lock()
	flow := o.devices[flowID]
	if flow != nil && cancel && flow.status == "pending" {
		flow.status = "canceled"
		flow.cancel()
	}
	var status string
	if flow != nil {
		status = flow.status
	}
	o.devicesMu.Unlock()
	if flow != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
		return
	}
	writeError(w, http.StatusNotFound, "Sign-in request is no longer available.")
}
