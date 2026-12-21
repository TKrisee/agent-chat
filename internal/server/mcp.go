package server

import (
	"errors"
	"net/http"

	"github.com/TKrisee/agent-chat/internal/store"
)

const mcpCredentialsLocked = "MCP credentials are locked. Unlock your system credential store and reopen Agent Chat."

const mcpProxyPath = "/api/mcp/proxy"

func (s *Server) SetMCPProxy(handler http.Handler) string {
	s.mcpProxy = handler
	return s.origin + mcpProxyPath
}

func (s *Server) mcpServers(w http.ResponseWriter, r *http.Request) {
	var servers []store.MCPDescriptor
	var err error
	switch r.Method {
	case http.MethodGet:
		servers, err = s.store.MCPServers(r.Context())
	case http.MethodPost:
		var input struct {
			ID      string                   `json:"id"`
			Servers map[string]store.MCPEdit `json:"mcpServers"`
		}
		if !decodeBody(w, r, &input) {
			return
		}
		servers, err = s.store.SaveMCPServers(r.Context(), input.ID, input.Servers)
		if err == nil && input.ID != "" && s.mcpOAuth != nil {
			s.mcpOAuth.cancelDeviceForServer(input.ID)
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if errors.Is(err, store.ErrMCPCredentialsHTTPS) {
		writeError(w, http.StatusBadRequest, "Use HTTPS for static MCP headers outside literal loopback")
		return
	}
	if errors.Is(err, store.ErrMCPCredentialsLocation) {
		writeError(w, http.StatusBadRequest, "Put MCP credentials in env or headers")
		return
	}
	if errors.Is(err, store.ErrMCPCredentialsLocked) {
		writeError(w, http.StatusServiceUnavailable, mcpCredentialsLocked)
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	for i := range servers {
		row := &servers[i]
		if row.URL == githubMCPURL && row.OAuthProvider == store.MCPOAuthGitHubDevice &&
			!row.Locked && row.SignedIn != nil && *row.SignedIn {
			row.InstallURL = githubMCPInstallURL
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": servers})
}

func (s *Server) removeMCPServer(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	if err := s.store.RemoveMCPServer(r.Context(), input.ID); err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.mcpOAuth != nil {
		s.mcpOAuth.cancelDeviceForServer(input.ID)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
