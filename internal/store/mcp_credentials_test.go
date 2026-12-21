package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"golang.org/x/oauth2"
)

func openMCPStore(t *testing.T, path string, backend *credentialtest.Backend) *Store {
	t.Helper()
	st, err := OpenWithVault(path, credential.New(backend, filepath.Dir(path)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func checkMCPStorage(t *testing.T, path string, secrets ...string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range secrets {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("credential bytes found in %s", filepath.Base(path)+suffix)
			}
		}
	}
}

func TestMCPMigrationVerifiesBeforeScrubbingAndRetriesLockedRows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	st := openStore(t, path)
	p, _, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://example.test/mcp"
	if _, err := st.db.ExecContext(ctx, `
DROP TABLE mcp_scrub_pending;
DROP TABLE mcp_credential_cleanup;
ALTER TABLE mcp_oauth DROP COLUMN credential_ref;
PRAGMA user_version=16;
INSERT INTO mcp_servers VALUES
 ('env','env',CAST('{"Command":"helper","Env":{"TOKEN":"legacy-env-secret"}}' AS BLOB),'r1'),
 ('http','http',CAST('{"URL":"https://example.test/other","Headers":{"Authorization":"legacy-header-secret"}}' AS BLOB),'r2'),
 ('oauth','oauth',CAST('{"URL":"https://example.test/mcp"}' AS BLOB),'r3'),
 ('public','public',CAST('{"Command":"public"}' AS BLOB),'r4');
INSERT INTO mcp_oauth VALUES('oauth',?,CAST('{"Config":{"ClientID":"test","ClientSecret":"legacy-client-secret"},"Token":{"access_token":"legacy-access-secret","refresh_token":"legacy-refresh-secret"}}' AS BLOB),1);
INSERT INTO project_mcp SELECT ?,id,1,0 FROM mcp_servers;
`, url, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	backend := credentialtest.New()
	backend.Before = func(op, _ string, _ []byte) error {
		if op == "get" {
			return credential.ErrUnavailable
		}
		return nil
	}
	st = openMCPStore(t, path, backend)
	list, err := st.MCPServers(ctx)
	if err != nil || len(list) != 4 || !list[0].Locked || !list[1].Locked || !list[2].Locked || list[3].Locked || strings.Join(list[0].EnvKeys, ",") != "TOKEN" || strings.Join(list[1].HeaderKeys, ",") != "Authorization" {
		t.Fatalf("missing locked registry metadata: %v", err)
	}
	view, _ := json.Marshal(list)
	if bytes.Contains(view, []byte("legacy-")) {
		t.Fatal("registry leaked a legacy value")
	}
	if _, err := st.MCPOAuthCredentials(ctx, "oauth", url); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("OAuth used unverified values: %v", err)
	}
	config, lockedGeneration, err := st.MCPConfig(ctx, OperatorID, p.ID, "lead")
	if err != nil || len(config) != 1 || config["public"].Command != "public" {
		t.Fatalf("locked credentials affected public configuration: %v", err)
	}
	// A full read outage also blocks cleanup from reading its manifests.
	var queued int
	if err := st.db.QueryRowContext(ctx, "SELECT count(*) FROM mcp_credential_cleanup").Scan(&queued); err != nil || queued != 3 {
		t.Fatalf("failed verification lost the cleanup journal: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	backend.Before = nil
	st = openMCPStore(t, path, backend)
	if err := st.db.QueryRowContext(ctx, "SELECT count(*) FROM mcp_credential_cleanup").Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("staged leftovers were not cleaned on retry: %v", err)
	}
	config, generation, err := st.MCPConfig(ctx, OperatorID, p.ID, "lead")
	if err != nil || len(config) != 4 || generation == lockedGeneration || config["env"].Env["TOKEN"] != "legacy-env-secret" || config["http"].Headers["Authorization"] != "legacy-header-secret" {
		t.Fatalf("lost static credentials or project grants: %v", err)
	}
	o, err := st.MCPOAuthCredentials(ctx, "oauth", url)
	if err != nil || o == nil || o.Config.ClientSecret != "legacy-client-secret" || o.Token.AccessToken != "legacy-access-secret" || o.Token.RefreshToken != "legacy-refresh-secret" {
		t.Fatalf("lost OAuth credentials: %v", err)
	}
	checkMCPStorage(t, path, "legacy-env-secret", "legacy-header-secret", "legacy-client-secret", "legacy-access-secret", "legacy-refresh-secret")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// A missing credential store after migration must never turn a protected
	// server into an unauthenticated one.
	st = openStore(t, path)
	defer st.Close()
	config, generation, err = st.MCPConfig(ctx, OperatorID, p.ID, "lead")
	if err != nil || len(config) != 1 || generation != lockedGeneration {
		t.Fatalf("runtime failed to omit missing credentials: %v", err)
	}
	if _, err := st.MCPOAuthCredentials(ctx, "oauth", url); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("missing OAuth ref did not lock: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// With the original OS entries gone, the operator can re-enter values
	// and sign in again. Omission must never silently erase missing keys.
	st = openMCPStore(t, path, credentialtest.New())
	if _, err := st.SaveMCPServers(ctx, "env", map[string]MCPEdit{"env": {Command: "helper"}}); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("omission lost missing credentials: %v", err)
	}
	value := "recovered-env-secret"
	if _, err := st.SaveMCPServers(ctx, "env", map[string]MCPEdit{"env": {Command: "helper", Env: map[string]*string{"TOKEN": &value}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveMCPServers(ctx, "http", map[string]MCPEdit{"http": {URL: "https://example.test/other", Headers: map[string]*string{"Authorization": nil}}}); err != nil {
		t.Fatal(err)
	}
	server, revision, err := st.MCPServerForOAuth(ctx, "oauth")
	if err != nil || server.URL != url {
		t.Fatalf("could not start replacement sign-in: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, "oauth", revision, url, o); err != nil {
		t.Fatal(err)
	}
	config, _, err = st.MCPConfig(ctx, OperatorID, p.ID, "lead")
	if err != nil || len(config) != 4 || config["env"].Env["TOKEN"] != value || len(config["http"].Headers) != 0 {
		t.Fatalf("explicit recovery failed: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, "oauth", revision, url, nil); err != nil {
		t.Fatal(err)
	}
	config, _, err = st.MCPConfig(ctx, OperatorID, p.ID, "lead")
	if err != nil || len(config) != 3 || config["oauth"].URL != "" {
		t.Fatalf("invalidated OAuth server remained available to the proxy: %v", err)
	}
}

func TestMCPRemovalScrubsPendingLegacyRows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "pending.sqlite")
	st := openStore(t, path)
	if _, err := st.db.ExecContext(ctx, `
INSERT INTO mcp_servers VALUES ('env','env','{"Command":"tool","Env":{"TOKEN":"remove-env-secret"}}','r1'),
 ('oauth','oauth','{"URL":"https://example.test/mcp"}','r2');
INSERT INTO mcp_oauth(server_id,target,data,required) VALUES('oauth','https://example.test/mcp','{"Token":{"access_token":"remove-access-secret"}}',1);`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, path)
	defer st.Close()
	for _, id := range []string{"env", "oauth"} {
		if err := st.RemoveMCPServer(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	checkMCPStorage(t, path, "remove-env-secret", "remove-access-secret")
}

func TestMCPCredentialSwapRollbackAndCleanup(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	backend := credentialtest.New()
	st := openMCPStore(t, path, backend)
	value := "first-env-secret"
	edit := map[string]MCPEdit{"fixture": {Command: "tool", Env: map[string]*string{"TOKEN": &value}}}
	list, err := st.SaveMCPServers(ctx, "", edit)
	if err != nil {
		t.Fatal(err)
	}
	id := list[0].ID
	initial := backend.Count()
	value = "replacement-env-secret"
	if _, err := st.SaveMCPServers(ctx, "", edit); !errors.Is(err, ErrInvalid) || backend.Count() != initial {
		t.Fatalf("failed import did not roll back: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER reject_update BEFORE UPDATE ON mcp_servers BEGIN SELECT RAISE(ABORT,'injected error'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveMCPServers(ctx, id, edit); err == nil || backend.Count() != initial {
		t.Fatal("SQL failure did not roll back staged replacement")
	}
	if _, err := st.db.ExecContext(ctx, "DROP TRIGGER reject_update"); err != nil {
		t.Fatal(err)
	}
	rows, err := st.mcpRows(ctx, " WHERE m.id=?", id)
	if err != nil || len(rows) != 1 {
		t.Fatal("lost original definition")
	}
	record, err := st.resolveMCP(ctx, rows[0])
	if err != nil || record.Env["TOKEN"] != "first-env-secret" {
		t.Fatal("lost original credential")
	}
	backend.Before = func(op, _ string, _ []byte) error {
		if op == "delete" {
			return credential.ErrUnavailable
		}
		return nil
	}
	if _, err := st.SaveMCPServers(ctx, id, edit); err != nil || backend.Count() <= initial {
		t.Fatalf("replacement failed: %v", err)
	}
	checkMCPStorage(t, path, "first-env-secret", "replacement-env-secret")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	backend.Before = nil
	st = openMCPStore(t, path, backend)
	if backend.Count() != initial {
		t.Fatal("obsolete items not retired on next start")
	}
	list, err = st.MCPServers(ctx)
	if err != nil || len(list) != 1 || list[0].Locked {
		t.Fatal("cleanup removed current reference")
	}
	if err := st.RemoveMCPServer(ctx, id); err != nil || backend.Count() != 0 {
		t.Fatalf("registration cleanup failed: %v", err)
	}
}

func TestMCPOAuthVaultRevisionFenceAndUnavailableStore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "oauth.sqlite")
	const url = "https://example.test/mcp"
	st := openStore(t, path)
	secret := "new-header-secret"
	if _, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"bad": {URL: url, Headers: map[string]*string{"Authorization": &secret}}}); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("accepted secret without vault: %v", err)
	}
	list, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"fixture": {URL: url}})
	if err != nil || len(list) != 1 {
		t.Fatalf("public registration failed: %v", err)
	}
	id := list[0].ID
	_, revision, err := st.MCPServerForOAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	oauth := &MCPOAuthCredentials{Config: oauth2.Config{ClientSecret: "new-client-secret"}, Token: oauth2.Token{AccessToken: "new-access-secret", RefreshToken: strings.Repeat("new-refresh-secret", 300)}}
	if err := st.SaveMCPOAuth(ctx, id, revision, url, oauth); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("accepted OAuth without vault: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	backend := credentialtest.New()
	st = openMCPStore(t, path, backend)
	if err := st.SaveMCPOAuth(ctx, id, revision, url, oauth); err != nil {
		t.Fatal(err)
	}
	initial := backend.Count()
	oauth.Token.AccessToken = "rotated-access-secret"
	if err := st.SaveMCPOAuth(ctx, id, revision, url, oauth); err != nil || backend.Count() != initial {
		t.Fatalf("refresh orphaned a credential: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, id, revision, url, nil); err != nil || backend.Count() != 0 {
		t.Fatalf("OAuth invalidation left tokens: %v", err)
	}
	if _, err := st.MCPOAuthCredentials(ctx, id, url); !errors.Is(err, ErrMCPSignInRequired) {
		t.Fatalf("invalidated OAuth permitted anonymous dispatch: %v", err)
	}
	if _, _, err := st.MCPServerForOAuth(ctx, id); err != nil {
		t.Fatalf("cannot initiate new sign-in: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, id, revision, url, oauth); err != nil {
		t.Fatal(err)
	}
	checkMCPStorage(t, path, secret, "new-client-secret", "new-access-secret", "new-refresh-secret", "rotated-access-secret")
	if _, err := st.SaveMCPServers(ctx, id, map[string]MCPEdit{"fixture": {URL: url + "/other"}}); err != nil || backend.Count() != 0 {
		t.Fatalf("target edit failed to revoke OAuth: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, id, revision, url, oauth); !errors.Is(err, ErrNotFound) || backend.Count() != 0 {
		t.Fatalf("stale refresh bypassed revision fence: %v", err)
	}
}

func TestMCPStagedReferenceSurvivesInterruptedSave(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "interrupted.sqlite")
	backend := credentialtest.New()
	st := openMCPStore(t, path, backend)
	backend.Before = func(op, account string, _ []byte) error {
		if op != "put" {
			return nil
		}
		var ref string
		if err := st.db.QueryRowContext(ctx, "SELECT ref FROM mcp_credential_cleanup").Scan(&ref); err != nil || !strings.Contains(account, "."+ref+".") {
			t.Fatalf("vault write preceded the cleanup journal: %v", err)
		}
		return nil
	}
	if _, err := st.stageCredential(ctx, []byte("interrupted-secret")); err != nil || backend.Count() == 0 {
		t.Fatalf("staging failed: %v", err)
	}
	// Reopen before the adopting transaction, without running normal cleanup.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	backend.Before = nil
	st = openMCPStore(t, path, backend)
	var pending int
	if err := st.db.QueryRowContext(ctx, "SELECT count(*) FROM mcp_credential_cleanup").Scan(&pending); err != nil || pending != 0 || backend.Count() != 0 {
		t.Fatalf("interrupted write was not removed: %v", err)
	}
	checkMCPStorage(t, path, "interrupted-secret")
}
