package project

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/credential/credentialtest"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func TestMCPProjectSessionIsRoleScopedAndRevokedOnQuietRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	credentials := credentialtest.New()
	db, err := store.Open(filepath.Join(t.TempDir(), "mcp.sqlite"), credential.New(credentials, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	chatter := "brief"
	if _, err := db.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{Chatter: &chatter}, nil); err != nil {
		t.Fatal(err)
	}
	p, ch, err := db.CreateProject(ctx, "", store.ProjectInput{Name: "Project", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	secret := "synthetic-upstream-secret"
	servers, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {URL: "https://upstream.example.test/mcp", Headers: map[string]*string{"Authorization": &secret}}})
	if err != nil {
		t.Fatal(err)
	}
	var promptReads atomic.Int32
	credentials.Before = func(op, _ string, _ []byte) error {
		if op == "get" {
			promptReads.Add(1)
			return credential.ErrUnavailable
		}
		return nil
	}
	id := servers[0].ID
	use := func(roles store.MCPRoles) {
		t.Helper()
		_, err := db.UpdateProjectSettings(ctx, p.ID, nil, map[string]store.MCPRoles{id: roles}, nil, nil, nil)
		news, read := db.PendingProjectInputs(ctx) // the Lead hears about the server before it works on
		if err := errors.Join(err, read, db.MarkProjectInput(ctx, messageIDs(news)...)); err != nil {
			t.Fatal(err)
		}
	}
	use(store.MCPRoles{Lead: true})
	proxy := mcpproxy.New(mcpproxy.Config{})
	defer proxy.Close()
	const endpoint = "http://127.0.0.1:8412/api/mcp/proxy"
	backend := &policyFixtureRunner{}
	e := newEngine(Config{Skills: noSkills(t), Store: db, Runner: backend, MCPProxy: proxy, MCPProxyURL: endpoint})
	defer e.closeLeads()
	s := &projectState{ProjectID: p.ID, ChannelID: ch.ID, Repository: workspace.Project{Folder: folder}}
	lead, at, err := e.lead(ctx, s, folder)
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
		role     string
		writable bool
	}{{"worker", true}, {"routing", false}} {
		c, err := e.open(ctx, folder, turn.role, "", "", turn.writable, turnScope{ProjectID: p.ID, mcpDirectory: folder})
		if err != nil {
			t.Fatal(err)
		}
		closeChannel(c)
		if backend.opens[len(backend.opens)-1].MCPProxy != nil {
			t.Fatalf("%s received MCP outside its authorization", turn.role)
		}
	}

	e.leave(at)
	reused, at, err := e.lead(ctx, s, folder)
	if err != nil || reused != lead {
		t.Fatalf("stable grants did not reuse the lead: %v", err)
	}
	use(store.MCPRoles{Worker: true})
	e.leave(at)
	next, _, err := e.lead(ctx, s, folder)
	if err != nil || next == lead || strings.Contains(backend.opens[len(backend.opens)-1].DeveloperInstructions, "role: fixture") {
		t.Fatalf("quiet lead restart did not apply revoked grants: reused=%v, err=%v", next == lead, err)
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
	workerOptions := backend.opens[len(backend.opens)-1]
	if guide := workerOptions.DeveloperInstructions; !strings.Contains(guide, "role: fixture") ||
		!strings.Contains(guide, "Do not probe a separate native connector") || strings.Contains(guide, secret) {
		t.Fatal("worker did not get names-only guidance for the scoped app connection")
	}
	closeChannel(worker)
	if request(latest.Token) != http.StatusUnauthorized {
		t.Fatal("closed worker retained its bearer")
	}
	if promptReads.Load() != 0 {
		t.Fatal("opening or restarting a project channel read connector credentials")
	}
}
