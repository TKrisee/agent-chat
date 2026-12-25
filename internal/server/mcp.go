package server

import (
	"context"
	"net/http"

	"github.com/TKrisee/slop-machine/internal/store"
)

const mcpCredentialsLocked = "MCP credentials are locked. Unlock your system credential store and reopen Slop Machine."

// MCPProxyPath is where agent sessions reach the MCP proxy.
const MCPProxyPath = "/api/mcp/proxy"

// mcpRow is a registry row as Settings shows it: the GitHub row also links the
// GitHub App install page, where the operator chooses which repos it may reach.
type mcpRow struct {
	store.MCPDescriptor
	InstallURL string `json:"installUrl,omitempty"`
}

func (s *Server) mcpServers(w http.ResponseWriter, r *http.Request) {
	servers, err := s.Store.MCPServers(r.Context())
	s.writeMCPServers(w, servers, err)
}

func (s *Server) saveMCPServers(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID      string                   `json:"id"`
		Servers map[string]store.MCPEdit `json:"mcpServers"`
	}
	if decodeBody(w, r, &input) {
		servers, err := s.Store.SaveMCPServers(r.Context(), input.ID, input.Servers)
		s.writeMCPServers(w, servers, err)
	}
}

func (s *Server) writeMCPServers(w http.ResponseWriter, servers []store.MCPDescriptor, err error) {
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	rows := make([]mcpRow, len(servers))
	for i, row := range servers {
		rows[i] = mcpRow{MCPDescriptor: row}
		if row.URL == githubMCPURL {
			rows[i].InstallURL = githubMCPInstallURL
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": rows})
}

func (s *Server) removeMCPServer(ctx context.Context, input idInput) (any, error) {
	return map[string]bool{"ok": true}, s.Store.RemoveMCPServer(ctx, input.ID)
}
