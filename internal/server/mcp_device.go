package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
	"golang.org/x/oauth2"
)

const maxMCPDeviceFlows = 24
const githubMCPInstallURL = "https://github.com/apps/agent-chat-orchestrator-mcp/installations/new"

type deviceProvider interface {
	Match(context.Context, string, http.Header) (bool, error)
	Start(context.Context) (deviceAuthorization, error)
	Poll(context.Context, string) (*oauth2.Token, string, time.Duration, error)
	Config() oauth2.Config
}

type mcpSignInStart struct {
	URL             string     `json:"url,omitempty"`
	FlowID          string     `json:"flowId,omitempty"`
	Status          string     `json:"status,omitempty"`
	UserCode        string     `json:"userCode,omitempty"`
	VerificationURI string     `json:"verificationUri,omitempty"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
	InstallURL      string     `json:"installUrl,omitempty"`
}

type mcpDeviceFlow struct {
	serverID string
	cancel   context.CancelFunc
	status   string
	message  string
	finished time.Time
}

func (f *mcpDeviceFlow) finish(status, message string) {
	if f.status == "pending" {
		f.status, f.message, f.finished = status, message, time.Now()
		f.cancel()
	}
}

func (o *MCPOAuth) Close() {
	o.devicesMu.Lock()
	o.devicesClosed = true
	for _, flow := range o.devices {
		flow.finish("canceled", "")
	}
	o.devicesMu.Unlock()
	o.devicesWG.Wait()
}

func (o *MCPOAuth) cancelDeviceForServer(id string) {
	o.devicesMu.Lock()
	defer o.devicesMu.Unlock()
	for _, flow := range o.devices {
		if flow.serverID == id {
			flow.finish("canceled", "")
		}
	}
}

func (o *MCPOAuth) startDevice(request context.Context, id, revision, target string) (mcpSignInStart, error) {
	if target != githubMCPURL {
		return mcpSignInStart{}, errMCPOAuth
	}
	if o.device.Config().ClientID == "" {
		return mcpSignInStart{}, errors.New("GitHub sign-in is unavailable in this build.")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return mcpSignInStart{}, errMCPOAuth
	}
	key := hex.EncodeToString(nonce[:])
	ctx, cancel := context.WithCancel(context.Background())
	flow := &mcpDeviceFlow{serverID: id, cancel: cancel, status: "pending"}
	o.devicesMu.Lock()
	for key, existing := range o.devices {
		if existing.serverID == id && existing.status == "pending" {
			existing.finish("canceled", "")
		}
		if !existing.finished.IsZero() && time.Since(existing.finished) >= 2*time.Minute {
			delete(o.devices, key)
		}
	}
	if o.devicesClosed || len(o.devices) >= maxMCPDeviceFlows {
		o.devicesMu.Unlock()
		cancel()
		return mcpSignInStart{}, errors.New("Too many sign-in requests. Try again shortly.")
	}
	o.devices[key] = flow
	o.devicesWG.Add(1)
	o.devicesMu.Unlock()

	startCtx, cancelStart := context.WithCancel(request)
	stop := context.AfterFunc(ctx, cancelStart)
	authorization, err := o.device.Start(startCtx)
	stop()
	cancelStart()
	if err != nil || ctx.Err() != nil || request.Err() != nil || authorization.DeviceCode == "" ||
		authorization.UserCode == "" || authorization.VerificationURI != githubVerificationURL ||
		authorization.ExpiresIn <= 0 || authorization.Interval <= 0 {
		o.devicesMu.Lock()
		delete(o.devices, key)
		flow.finish("failed", "")
		o.devicesMu.Unlock()
		o.devicesWG.Done()
		return mcpSignInStart{}, errors.New("Could not start GitHub device sign-in.")
	}
	expires := time.Now().UTC().Add(authorization.ExpiresIn).Truncate(time.Second)
	go func() {
		defer o.devicesWG.Done()
		o.pollDevice(ctx, flow, revision, target, authorization, expires)
	}()
	return mcpSignInStart{FlowID: key, Status: "pending", UserCode: authorization.UserCode,
		VerificationURI: authorization.VerificationURI, ExpiresAt: &expires, InstallURL: githubMCPInstallURL}, nil
}

func (o *MCPOAuth) pollDevice(ctx context.Context, flow *mcpDeviceFlow, revision, target string, authorization deviceAuthorization, expires time.Time) {
	ctx, cancel := context.WithDeadline(ctx, expires)
	defer cancel()
	finish := func(status, message string) {
		o.devicesMu.Lock()
		defer o.devicesMu.Unlock()
		flow.finish(status, message)
	}
	defer finish("failed", "GitHub sign-in could not be completed. Try again.")
	interval := authorization.Interval
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				finish("expired", "")
			}
			return
		case <-timer.C:
		}
		server, current, err := o.database.MCPServerForOAuth(ctx, flow.serverID)
		if err != nil || current != revision || server.URL != target || len(server.Headers) != 0 {
			finish("canceled", "")
			return
		}
		token, status, next, err := o.device.Poll(ctx, authorization.DeviceCode)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			finish("expired", "")
			return
		}
		if err != nil {
			return
		}
		switch status {
		case "pending":
			interval = max(interval, next)
		case "slow_down":
			interval = max(interval+5*time.Second, next)
		case "denied", "expired":
			finish(status, "")
			return
		case "success":
			if ctx.Err() == nil && token.Valid() {
				o.saveDevice(ctx, flow, revision, target, token)
			}
			return
		default:
			return
		}
	}
}

func (o *MCPOAuth) saveDevice(ctx context.Context, flow *mcpDeviceFlow, revision, target string, token *oauth2.Token) {
	o.credentialsMu.Lock()
	defer o.credentialsMu.Unlock()
	o.devicesMu.Lock()
	defer o.devicesMu.Unlock()
	if flow.status != "pending" || ctx.Err() != nil {
		return
	}
	err := o.database.SaveMCPOAuth(ctx, flow.serverID, revision, target, &store.MCPOAuthCredentials{
		Provider: store.MCPOAuthGitHubDevice, Config: o.device.Config(), Token: *token,
	})
	switch {
	case err == nil:
		flow.finish("signed_in", "")
	case errors.Is(err, store.ErrMCPCredentialsLocked):
		flow.finish("failed", mcpCredentialsLocked)
	case errors.Is(err, store.ErrNotFound):
		flow.finish("canceled", "")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		flow.finish("expired", "")
	}
}

func (s *Server) mcpDeviceStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if allowMethod(w, r, http.MethodGet) {
		s.writeDeviceStatus(w, r.URL.Query().Get("flowId"), false)
	}
}

func (s *Server) mcpDeviceCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	var input struct {
		FlowID string `json:"flowId"`
	}
	if decodeBody(w, r, &input) {
		s.writeDeviceStatus(w, input.FlowID, true)
	}
}

func (s *Server) writeDeviceStatus(w http.ResponseWriter, key string, cancel bool) {
	if o := s.mcpOAuth; o != nil && len(key) == 32 {
		o.devicesMu.Lock()
		flow := o.devices[key]
		if flow != nil {
			if cancel {
				flow.finish("canceled", "")
			}
			result := struct {
				Status  string `json:"status"`
				Message string `json:"message,omitempty"`
			}{Status: flow.status, Message: flow.message}
			o.devicesMu.Unlock()
			writeJSON(w, http.StatusOK, result)
			return
		}
		o.devicesMu.Unlock()
	}
	writeError(w, http.StatusNotFound, "Sign-in request is no longer available.")
}
