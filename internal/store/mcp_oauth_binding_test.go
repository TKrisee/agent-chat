package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/internal/credential/credentialtest"
	"golang.org/x/oauth2"
)

func TestMCPOAuthVaultBindingResistsSQLiteRerouting(t *testing.T) {
	ctx := t.Context()
	st := openMCPStore(t, filepath.Join(t.TempDir(), "binding.sqlite"), credentialtest.New())
	const original = "https://original.example.test/mcp"
	const different = "https://different.example.test/mcp"
	servers, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"first": {URL: original}, "second": {URL: original}})
	if err != nil || len(servers) != 2 {
		t.Fatalf("register fixtures: %v", err)
	}
	first, second := servers[0].ID, servers[1].ID
	_, revision, err := st.MCPServerForOAuth(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"", MCPOAuthGitHubDevice} {
		t.Run("provider="+provider, func(t *testing.T) {
			ctx := t.Context()
			creds := &MCPOAuthCredentials{Provider: provider, Token: oauth2.Token{AccessToken: "sample-test-auth"}}
			if err := st.SaveMCPOAuth(ctx, first, revision, original, creds); err != nil {
				t.Fatal(err)
			}
			value, err := st.MCPOAuthCredentials(ctx, first, original)
			if err != nil || value == nil || value.Provider != provider || value.Token.AccessToken != creds.Token.AccessToken {
				t.Fatalf("original binding failed: %v", err)
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE mcp_servers SET data=json_set(data,'$.URL',?) WHERE id=?`, different, first); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE mcp_oauth SET target=? WHERE server_id=?`, different, first); err != nil {
				t.Fatal(err)
			}
			if value, err := st.MCPOAuthCredentials(ctx, first, different); value != nil || !errors.Is(err, ErrMCPCredentialsLocked) {
				t.Fatal("SQLite target changes exposed an OAuth credential")
			}
			list, err := st.MCPServers(ctx)
			if err != nil || len(list) != 2 || !list[0].Locked {
				t.Fatal("registry did not flag the mismatched credential as locked")
			}
			if _, err := st.db.ExecContext(ctx, `INSERT INTO mcp_oauth (server_id,target,credential_ref,required)
				SELECT ?,?,credential_ref,1 FROM mcp_oauth WHERE server_id=?
				ON CONFLICT(server_id) DO UPDATE SET credential_ref=excluded.credential_ref`, second, original, first); err != nil {
				t.Fatal(err)
			}
			if value, err := st.MCPOAuthCredentials(ctx, second, original); value != nil || !errors.Is(err, ErrMCPCredentialsLocked) {
				t.Fatal("copying the SQLite reference to a different server exposed an OAuth credential")
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE mcp_servers SET data=json_set(data,'$.URL',?) WHERE id=?`, original, first); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE mcp_oauth SET target=? WHERE server_id=?`, original, first); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMCPOAuthVaultAllowsOnlyOriginalUnboundGenericRecords(t *testing.T) {
	ctx := t.Context()
	st := openMCPStore(t, filepath.Join(t.TempDir(), "legacy.sqlite"), credentialtest.New())
	const target = "https://legacy.example.test/mcp"
	for _, provider := range []string{"", MCPOAuthGitHubDevice} {
		credentials := &MCPOAuthCredentials{Provider: provider, Token: oauth2.Token{AccessToken: "synthetic-legacy-auth"}}
		payload, err := json.Marshal(credentials)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := st.vault.Save(ctx, payload)
		if err != nil {
			t.Fatal(err)
		}
		got, err := st.loadBoundMCPOAuth(ctx, "synthetic-server", target, ref)
		if provider == "" {
			if err != nil || got == nil || got.Token.AccessToken != credentials.Token.AccessToken {
				t.Fatal("original generic OAuth record ceased to work")
			}
		} else if got != nil || !errors.Is(err, ErrMCPCredentialsLocked) {
			t.Fatal("provider-marked OAuth record without binding was accepted as legacy")
		}
	}
}
