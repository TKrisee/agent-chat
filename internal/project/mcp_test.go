package project

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestMCPProjectSessionIsRoleScopedAndRevokedOnQuietRestart(t *testing.T) {
	ctx := t.Context()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithVault(filepath.Join(t.TempDir(), "mcp.sqlite"), credential.New(credentialtest.New(), t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, ch, err := db.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Project", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	secret := "synthetic-upstream-secret"
	servers, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {URL: "https://upstream.example.test/mcp", Headers: map[string]*string{"Authorization": &secret}}})
	if err != nil {
		t.Fatal(err)
	}
	id := servers[0].ID
	_, err = db.UpdateProjectPreferences(ctx, store.OperatorID, p.ID, nil, map[string]store.MCPRoles{id: {Lead: true}})
	if err != nil {
		t.Fatal(err)
	}
	proxy := mcpproxy.New(mcpproxy.Config{})
	defer proxy.Close()
	const endpoint = "http://127.0.0.1:8412/api/mcp/proxy"
	backend := &policyFixtureRunner{}
	e := &Engine{cfg: Config{Store: db, Runner: backend, MCPProxy: proxy, MCPProxyURL: endpoint}, leads: map[string]runner.Channel{}, leadMCP: map[string]string{}}
	defer e.closeLeads()
	s := &projectState{ProjectID: p.ID, ChannelID: ch.ID, Repository: workspace.Project{Folder: folder}}
	lead, err := e.lead(ctx, s, folder)
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.opens[0]
	if opts.MCPProxy == nil || opts.MCPProxy.URL != endpoint || opts.MCPProxy.Token == "" || opts.MCPProxy.Token == secret {
		t.Fatal("provider did not receive only the scoped proxy connection")
	}
	request := func(token string) int {
		r := httptest.NewRequest(http.MethodGet, endpoint, nil)
		r.RemoteAddr = "127.0.0.1:33333"
		r.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, r)
		return rr.Code
	}
	if request(opts.MCPProxy.Token) == http.StatusUnauthorized {
		t.Fatal("current session rejected its token")
	}
	for _, turn := range []struct {
		role       string
		writable   bool
		statusOnly bool
	}{
		{"worker", true, false}, {"lead", false, true}, {"routing", false, false},
	} {
		c, err := e.open(ctx, folder, turn.role, "", "", turn.writable, turnScope{ProjectID: p.ID, mcpDirectory: folder, StatusOnly: turn.statusOnly})
		if err != nil {
			t.Fatal(err)
		}
		closeChannel(c)
		if backend.opens[len(backend.opens)-1].MCPProxy != nil {
			t.Fatalf("%s received MCP outside its authorization", turn.role)
		}
	}

	reused, err := e.lead(ctx, s, folder)
	if err != nil || reused != lead {
		t.Fatalf("stable grants did not reuse the lead: %v", err)
	}
	_, err = db.UpdateProjectPreferences(ctx, store.OperatorID, p.ID, nil, map[string]store.MCPRoles{id: {Worker: true}})
	if err != nil {
		t.Fatal(err)
	}
	next, err := e.lead(ctx, s, folder)
	if err != nil || next == lead || backend.opens[len(backend.opens)-1].MCPProxy != nil {
		t.Fatalf("quiet lead restart did not apply revoked grants: %v", err)
	}
	if request(opts.MCPProxy.Token) != http.StatusUnauthorized {
		t.Fatal("replaced session retained its bearer")
	}
	worker, err := e.open(ctx, folder, "worker", "", "", true, turnScope{ProjectID: p.ID, mcpDirectory: folder})
	if err != nil {
		t.Fatal(err)
	}
	latest := backend.opens[len(backend.opens)-1].MCPProxy
	if latest == nil || latest.Token == opts.MCPProxy.Token {
		t.Fatal("worker did not receive an independent session token")
	}
	closeChannel(worker)
	if request(latest.Token) != http.StatusUnauthorized {
		t.Fatal("closed worker retained its bearer")
	}
}
