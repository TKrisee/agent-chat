package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestMCPRegistryProjectSwitchesAndCredentialEdits(t *testing.T) {
	vault := credentialtest.New()
	db, err := store.OpenWithVault(filepath.Join(t.TempDir(), "mcp.sqlite"), credential.New(vault, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	project, _, err := db.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const host = "127.0.0.1:8412"
	handler, err := New(db, host, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	call := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Content-Type", "application/json")
		if path == "/api/session" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launchURL(t, handler).Fragment, "t="))
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || strings.Contains(out.Body.String(), "secret-example") {
			t.Fatalf("%s %s got status %d, want %d, or returned a secret", method, path, out.Code, status)
		}
		return out
	}
	const registry = "/api/mcp/servers"
	call("GET", registry, "", 401)
	cookie = call("POST", "/api/session", "", 200).Result().Cookies()[0]
	vault.Before = func(string, string, []byte) error { return credential.ErrUnavailable }
	locked := call("POST", registry, `{"mcpServers":{"locked":{"url":"https://fixture.example.test","headers":{"Authorization":"secret-example"}}}}`, http.StatusServiceUnavailable)
	if !strings.Contains(locked.Body.String(), "MCP credentials are locked") {
		t.Fatal("secret-bearing save did not explain the locked credential store")
	}
	call("POST", registry, `{"mcpServers":{"public":{"url":"https://fixture.example.test"}}}`, http.StatusOK)
	public, err := db.MCPServers(ctx)
	if err != nil || len(public) != 1 || public[0].Name != "public" {
		t.Fatal("locked secret save persisted or secret-free server was blocked")
	}
	call("POST", registry+"/remove", `{"id":"`+public[0].ID+`"}`, http.StatusOK)
	vault.Before = nil
	call("POST", registry, `{"mcpServers":{"bad":{"url":"https://user:secret-example@example.test"}}}`, 400)
	for _, args := range []string{
		`["--token","secret-example"]`,
		`["--api-key=secret-example"]`,
		`["-H","Authorization: Bearer secret-example"]`,
		`["--header=Proxy-Authorization: Basic secret-example"]`,
	} {
		rejected := call("POST", registry, `{"mcpServers":{"bad":{"command":"helper","args":`+args+`}}}`, 400)
		if !strings.Contains(rejected.Body.String(), "env or headers") {
			t.Fatal("missing safe credential guidance")
		}
	}
	remote := call("POST", registry, `{"mcpServers":{"plain":{"url":"http://mcp.example.test/mcp","headers":{"Authorization":"secret-example"}}}}`, 400)
	if !strings.Contains(remote.Body.String(), "HTTPS") {
		t.Fatal("missing explicit HTTPS requirement")
	}
	call("POST", registry, `{"mcpServers":{"plain":{"url":"http://localhost:8413/mcp","headers":{"Authorization":"secret-example"}}}}`, 400)
	added := call("POST", registry, `{"mcpServers":{"toolbox":{"command":"helper","args":["run"],"env":{"TOKEN":"secret-example-1"}}}}`, 200)
	var view struct{ Servers []store.MCPDescriptor }
	if err := json.Unmarshal(added.Body.Bytes(), &view); err != nil || len(view.Servers) != 1 {
		t.Fatalf("registry view not returned: %v", err)
	}
	server := view.Servers[0]
	if server.ID == "" || server.Transport != "stdio" || strings.Join(server.EnvKeys, ",") != "TOKEN" {
		t.Fatal("missing sanitized registry fields")
	}
	config := func(role string) (map[string]store.MCPRuntimeServer, string) {
		t.Helper()
		records, rev, err := db.MCPConfig(ctx, store.OperatorID, project.ID, role)
		if err != nil {
			t.Fatal(err)
		}
		return records, rev
	}
	if records, _ := config("lead"); len(records) != 0 {
		t.Fatal("new MCP server is enabled by default")
	}
	projectBody := `{"projectId":"` + project.ID + `"`
	call("POST", "/api/project", projectBody+`,"mcpServers":{"`+server.ID+`":{"lead":true}}}`, 200)
	if records, _ := config("worker"); len(records) != 0 {
		t.Fatal("lead switch also enabled workers")
	}
	if records, _ := config("lead"); records["toolbox"].Env["TOKEN"] != "secret-example-1" {
		t.Fatal("enabled runtime did not receive configured secret")
	}
	call("POST", "/api/project", projectBody+`,"profile":"balanced"}`, 200)
	if records, _ := config("lead"); len(records) != 1 {
		t.Fatal("unrelated override lost switch")
	}
	edit := `{"id":"` + server.ID + `","mcpServers":{"toolbox":{"command":"helper",`
	call("POST", registry, edit+`"args":["run"]}}}`, 200)
	if records, _ := config("lead"); records["toolbox"].Env["TOKEN"] != "secret-example-1" {
		t.Fatal("omitted secret was lost")
	}
	_, initialRev := config("lead")
	call("POST", registry, edit+`"args":["other"]}}}`, 400)
	if _, rev := config("lead"); rev != initialRev {
		t.Fatal("rejected destination changed live config")
	}
	call("POST", registry, edit+`"args":["run"],"env":{"TOKEN":"secret-example-rotation"}}}}`, 200)
	if records, _ := config("lead"); records["toolbox"].Env["TOKEN"] != "secret-example-rotation" {
		t.Fatal("same-target rotation lost the existing project grant")
	}
	seq, err := db.Sequence(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	wake := db.EventsChanged()
	call("POST", registry, edit+`"args":["other"],"env":{"TOKEN":"secret-example-2"}}}}`, 200)
	if records, _ := config("lead"); len(records) != 0 {
		t.Fatal("target edit kept the prior grant")
	}
	select {
	case <-wake:
	default:
		t.Fatal("target edit did not notify event readers")
	}
	events, err := db.Events(ctx, store.OperatorID, seq, 10)
	if err != nil || len(events) != 1 || events[0].Type != "project.updated" {
		t.Fatalf("target edit did not emit project change: %v", err)
	}
	var changed store.Project
	if err := json.Unmarshal(events[0].Data, &changed); err != nil || changed.ID != project.ID || len(changed.MCPServers) != 0 {
		t.Fatal("project event did not reflect cleared grants")
	}
	afterEdit := call("GET", "/api/snapshot", "", 200)
	if strings.Contains(afterEdit.Body.String(), server.ID) {
		t.Fatal("snapshot still shows a revoked grant")
	}
	call("POST", "/api/project", projectBody+`,"mcpServers":{"`+server.ID+`":{"lead":true}}}`, 200)
	if records, _ := config("lead"); records["toolbox"].Env["TOKEN"] != "secret-example-2" {
		t.Fatal("fresh credentials did not replace the old definition after explicit reapproval")
	}
	call("POST", registry, edit+`"args":["other"],"env":{"TOKEN":null}}}}`, 200)
	if records, _ := config("lead"); len(records["toolbox"].Env) != 0 {
		t.Fatal("explicit null did not remove the secret")
	}

	before := call("GET", "/api/snapshot", "", 200)
	if !strings.Contains(before.Body.String(), server.ID) {
		t.Fatal("project switch did not persist in snapshot")
	}
	call("POST", registry+"/remove", `{"id":"`+server.ID+`"}`, 200)
	if records, _ := config("lead"); len(records) != 0 {
		t.Fatal("deletion left an enabled definition")
	}
	after := call("GET", "/api/snapshot", "", 200)
	if strings.Contains(after.Body.String(), server.ID) {
		t.Fatal("deletion left a project switch")
	}
	call("POST", "/api/project", projectBody+`,"mcpServers":{"`+server.ID+`":{"lead":true}}}`, 400)
	for _, target := range []struct{ url, headers string }{
		{"http://mcp.example.test/mcp", ""},
		{"http://127.0.0.1:8413/mcp", `,"headers":{"Authorization":"secret-example"}`},
		{"http://[::1]:8413/mcp", `,"headers":{"Authorization":"secret-example"}`},
	} {
		call("POST", registry, `{"mcpServers":{"known":{"url":"`+target.url+`"`+target.headers+`}}}`, 200)
		servers, err := db.MCPServers(ctx)
		if err != nil || len(servers) != 1 {
			t.Fatalf("valid HTTP registration failed: %v", err)
		}
		call("POST", registry+"/remove", `{"id":"`+servers[0].ID+`"}`, 200)
	}

}
