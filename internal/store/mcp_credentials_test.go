package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/credential/credentialtest"
	"golang.org/x/oauth2"
)

func openMCPStore(t *testing.T, path string, backend *credentialtest.Backend) *Store {
	t.Helper()
	st, err := Open(path, credential.New(backend, filepath.Dir(path)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// resolvedMCP resolves every connector a role can use now, the way the MCP
// proxy does: a locked or signed-out connector is left out.
func resolvedMCP(t *testing.T, st *Store, projectID, role string) (map[string]MCPRuntimeServer, string) {
	t.Helper()
	catalog, _, err := st.MCPRuntimeCatalog(t.Context(), projectID, role)
	if err != nil {
		t.Fatal(err)
	}
	servers := map[string]MCPRuntimeServer{}
	var revisions []string
	for name, def := range catalog {
		server, err := st.ResolveMCPRuntime(t.Context(), projectID, role, def.ID, def.Revision)
		if errors.Is(err, ErrMCPCredentialsLocked) || errors.Is(err, ErrMCPSignInRequired) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		servers[name] = server
		revisions = append(revisions, def.Revision)
	}
	slices.Sort(revisions)
	return servers, strings.Join(revisions, ",")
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

func TestMCPCredentialsAreReadOnlyWhenUsed(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	backend := credentialtest.New()
	st := openMCPStore(t, path, backend)
	p, _ := newProject(t, st, "Project")
	secret := "synthetic-env-secret"
	const target = "https://example.test/mcp"
	list, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{
		"env":    {Command: "fixture", Env: map[string]*string{"TOKEN": &secret}},
		"oauth":  {URL: target},
		"public": {Command: "public"},
	})
	if err != nil || len(list) != 3 {
		t.Fatalf("register: %v", err)
	}
	id := list[1].ID
	if err := st.SaveMCPOAuth(ctx, id, target, &MCPOAuthCredentials{Token: oauth2.Token{AccessToken: "synthetic-access-secret"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "INSERT INTO project_mcp SELECT ?,id,1,0 FROM mcp_servers", p.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reads := 0
	backend.Before = func(op, _ string, _ []byte) error {
		if op != "get" {
			t.Fatalf("unexpected credential operation: %s", op)
		}
		reads++
		return credential.ErrUnavailable
	}
	st = openMCPStore(t, path, backend)
	if _, err := st.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if catalog, err := st.MCPPermissionServers(ctx, p.ID); err != nil || len(catalog) != 3 {
		t.Fatalf("connector catalog: %v", err)
	}
	catalog, _, err := st.MCPRuntimeCatalog(ctx, p.ID, "lead")
	if err != nil || len(catalog) != 3 || !catalog["env"].Protected || !catalog["oauth"].OAuth ||
		!catalog["oauth"].Protected || catalog["public"].Protected {
		t.Fatalf("connector metadata: %v", err)
	}
	env := catalog["env"]
	if _, err := st.ResolveMCPRuntime(ctx, p.ID, "worker", env.ID, env.Revision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ungranted connector resolved: %v", err)
	}
	resolvedMCP(t, st, p.ID, "worker")
	if reads != 0 {
		t.Fatalf("startup, UI or unrelated role touched the credential store: %d reads", reads)
	}
	config, locked := resolvedMCP(t, st, p.ID, "lead")
	if reads == 0 || len(config) != 1 || config["public"].Command != "public" {
		t.Fatal("runtime failed to isolate unavailable credentials")
	}
	list, err = st.MCPServers(ctx)
	if err != nil || len(list) != 3 || !list[0].Locked || !list[1].Locked || list[2].Locked {
		t.Fatalf("settings did not expose locked connectors: %v", err)
	}
	if _, err := st.MCPOAuthCredentials(ctx, id, target); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("locked OAuth allowed anonymous use: %v", err)
	}
	for _, def := range []MCPRuntimeDefinition{env, catalog["oauth"]} {
		if _, err := st.ResolveMCPRuntime(ctx, p.ID, "lead", def.ID, def.Revision); !errors.Is(err, ErrMCPCredentialsLocked) {
			t.Fatalf("runtime failed to lock protected server: %v", err)
		}
	}
	backend.Before = nil
	config, unlocked := resolvedMCP(t, st, p.ID, "lead")
	if unlocked == locked || len(config) != 3 || config["env"].Env["TOKEN"] != secret || config["oauth"].URL != target {
		t.Fatal("first authorized read failed to recover connectors")
	}
	if err := st.SaveMCPOAuth(ctx, id, target, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveMCPRuntime(ctx, p.ID, "lead", id, catalog["oauth"].Revision); !errors.Is(err, ErrMCPSignInRequired) {
		t.Fatalf("missing sign-in allowed anonymous use: %v", err)
	}
}

// A server has one item in the credential store: a new value replaces it, and
// it goes with the server.
func TestMCPSecretIsReplacedAndDeletedWithItsServer(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	backend := credentialtest.New()
	st := openMCPStore(t, path, backend)
	secret := func(value string) map[string]MCPEdit {
		return map[string]MCPEdit{"fixture": {Command: "tool", Env: map[string]*string{"TOKEN": &value}}}
	}
	list, err := st.SaveMCPServers(ctx, "", secret("first-env-secret"))
	if err != nil || backend.Count() != 1 {
		t.Fatalf("register: %v, %d items", err, backend.Count())
	}
	id := list[0].ID
	if _, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"FIXTURE": secret("other-env-secret")["fixture"]}); !errors.Is(err, ErrInvalid) || backend.Count() != 1 {
		t.Fatalf("a taken name was accepted or left a secret behind: %v, %d items", err, backend.Count())
	}
	if _, err := st.SaveMCPServers(ctx, id, secret("replacement-env-secret")); err != nil || backend.Count() != 1 {
		t.Fatalf("replace: %v, %d items", err, backend.Count())
	}
	checkMCPStorage(t, path, "first-env-secret", "replacement-env-secret")
	p, _ := newProject(t, st, "Project")
	if _, err := st.db.ExecContext(ctx, "INSERT INTO project_mcp SELECT ?,id,1,0 FROM mcp_servers", p.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openMCPStore(t, path, backend)
	if servers, _ := resolvedMCP(t, st, p.ID, "lead"); servers["fixture"].Env["TOKEN"] != "replacement-env-secret" {
		t.Fatal("the replaced secret did not survive a restart")
	}
	backend.Before = func(string, string, []byte) error { return credential.ErrUnavailable }
	if _, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"second": secret("locked-env-secret")["fixture"]}); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("a locked store took a secret: %v", err)
	}
	if err := st.RemoveMCPServer(ctx, id); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("a server went without its secret: %v", err)
	}
	if list, err := st.MCPServers(ctx); err != nil || len(list) != 1 {
		t.Fatalf("a refused change was kept: %v", err)
	}
	backend.Before = nil
	if err := st.RemoveMCPServer(ctx, id); err != nil || backend.Count() != 0 {
		t.Fatalf("remove: %v, %d items", err, backend.Count())
	}
}

func TestMCPSignInFollowsItsServer(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "oauth.sqlite")
	const url = "https://example.test/mcp"
	st := openStore(t, path)
	secret := "new-header-secret"
	if _, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"bad": {URL: url, Headers: map[string]*string{"Authorization": &secret}}}); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("accepted secret without a credential store: %v", err)
	}
	list, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"fixture": {URL: url}})
	if err != nil || len(list) != 1 {
		t.Fatalf("public registration failed: %v", err)
	}
	id := list[0].ID
	oauth := &MCPOAuthCredentials{Config: oauth2.Config{ClientSecret: "new-client-secret"}, Token: oauth2.Token{AccessToken: "new-access-secret", RefreshToken: strings.Repeat("new-refresh-secret", 300)}}
	if err := st.SaveMCPOAuth(ctx, id, url, oauth); !errors.Is(err, ErrMCPCredentialsLocked) {
		t.Fatalf("accepted a sign-in without a credential store: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	backend := credentialtest.New()
	st = openMCPStore(t, path, backend)
	save := func() {
		t.Helper()
		if err := st.SaveMCPOAuth(ctx, id, url, oauth); err != nil {
			t.Fatal(err)
		}
	}
	save()
	initial := backend.Count()
	oauth.Token.AccessToken = "rotated-access-secret"
	save()
	if saved, err := st.MCPOAuthCredentials(ctx, id, url); err != nil || saved.Token.AccessToken != "rotated-access-secret" || backend.Count() != initial {
		t.Fatalf("a refreshed sign-in did not replace the old one: %v, %d items", err, backend.Count())
	}
	if found, err := st.MCPSignedInServer(ctx, url); err != nil || found != id {
		t.Fatalf("signed-in server not found: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, id, url, nil); err != nil || backend.Count() != 0 {
		t.Fatalf("OAuth invalidation left tokens: %v", err)
	}
	if _, err := st.MCPOAuthCredentials(ctx, id, url); !errors.Is(err, ErrMCPSignInRequired) {
		t.Fatalf("invalidated OAuth permitted anonymous dispatch: %v", err)
	}
	if _, err := st.MCPSignedInServer(ctx, url); !errors.Is(err, ErrMCPSignInRequired) {
		t.Fatalf("a signed-out server counts as signed in: %v", err)
	}
	save()
	checkMCPStorage(t, path, secret, "new-client-secret", "new-access-secret", "new-refresh-secret", "rotated-access-secret")
	if _, err := st.SaveMCPServers(ctx, id, map[string]MCPEdit{"renamed": {URL: url}}); err != nil {
		t.Fatal(err)
	}
	if saved, err := st.MCPOAuthCredentials(ctx, id, url); err != nil || saved == nil {
		t.Fatalf("a new name dropped the sign-in: %v", err)
	}
	if _, err := st.SaveMCPServers(ctx, id, map[string]MCPEdit{"renamed": {URL: url + "/other"}}); err != nil || backend.Count() != 0 {
		t.Fatalf("a new address kept the sign-in: %v", err)
	}
	if err := st.SaveMCPOAuth(ctx, id, url, oauth); !errors.Is(err, ErrNotFound) || backend.Count() != 0 {
		t.Fatalf("a sign-in to the old address was saved: %v", err)
	}
}

// The Lead hears about a server once the project can use it: when it is
// switched on, or after the sign-in it needs. A finished project has no Lead
// at work.
func TestTheLeadHearsWhichServersTheProjectCanUse(t *testing.T) {
	ctx := t.Context()
	st := openMCPStore(t, filepath.Join(t.TempDir(), "registry.sqlite"), credentialtest.New())
	p, _ := newProject(t, st, "Project")
	const target = "https://example.test/mcp"
	list, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"levels": {Command: "fixture"}, "tasks": {URL: target}})
	if err != nil {
		t.Fatal(err)
	}
	levels, tasks := list[0].ID, list[1].ID
	signIn := func(credentials *MCPOAuthCredentials) {
		t.Helper()
		if err := st.SaveMCPOAuth(ctx, tasks, target, credentials); err != nil {
			t.Fatal(err)
		}
	}
	token := &MCPOAuthCredentials{Token: oauth2.Token{AccessToken: "synthetic-access-secret"}}
	signIn(token)
	signIn(nil)
	use := func(roles map[string]MCPRoles) {
		t.Helper()
		if _, err := st.UpdateProjectSettings(ctx, p.ID, nil, roles, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	heard := func(want ...string) {
		t.Helper()
		waiting, err := st.PendingProjectInputs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, message := range waiting {
			if message.TargetMemberID != "lead:"+p.ID || message.Author.Kind != "app" {
				t.Fatalf("not for the Lead: %+v", message)
			}
			got = append(got, message.Text)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the Lead heard %q, want %q", got, want)
		}
	}
	use(map[string]MCPRoles{levels: {Lead: true}, tasks: {Lead: true, Worker: true}})
	heard("The Lead can use levels now.")
	use(map[string]MCPRoles{levels: {Lead: true, Worker: true}, tasks: {Lead: true, Worker: true}})
	heard("The Lead can use levels now.", "The workers can use levels now.")
	<-st.ProjectAccessChanges()
	signIn(token)
	select {
	case <-st.ProjectAccessChanges():
	default:
		t.Fatal("nothing wakes the Lead after the sign-in")
	}
	signIn(token) // a refreshed one
	heard("The Lead can use levels now.", "The workers can use levels now.", "This project can use tasks now.")
}

// What an open card asks for is ticked off while the project can use the
// server, and the Lead hears once when it can't any more: after its switch,
// its lost sign-in or its removal.
func TestTheSetupStepsFollowTheConnection(t *testing.T) {
	ctx := t.Context()
	st := openMCPStore(t, filepath.Join(t.TempDir(), "registry.sqlite"), credentialtest.New())
	p, channel := newProject(t, st, "Project")
	const target = "https://example.test/mcp"
	list, err := st.SaveMCPServers(ctx, "", map[string]MCPEdit{"levels": {Command: "fixture"}, "tasks": {URL: target}})
	if err != nil {
		t.Fatal(err)
	}
	levels, tasks := list[0].ID, list[1].ID
	server := func(name string) *string { return &name }
	card, err := st.SaveQuestion(ctx, QuestionInput{ChannelID: channel.ID, ClientID: "setup", Question: "Can you connect these?", Blocking: true,
		Setup: []SetupStep{{Text: "Switch on Levels.", Server: server("Levels")}, {Text: "Sign in to tasks.", Server: server("tasks")}, {Text: "Open the editor."}}})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	use := func(roles map[string]MCPRoles) error {
		_, err := st.UpdateProjectSettings(ctx, p.ID, nil, roles, nil, nil, nil)
		return err
	}
	both := MCPRoles{Lead: true, Worker: true}
	after := func(news string, done ...bool) {
		t.Helper()
		waiting, err := st.PendingProjectInputs(ctx)
		if err != nil || len(waiting) == 0 || waiting[len(waiting)-1].Text != news {
			t.Fatalf("the Lead heard %+v, want %q last: %v", waiting, news, err)
		}
		now, err := st.Message(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i, step := range now.Card.Setup {
			if step.Done != done[i] {
				t.Fatalf("after %q the steps are %+v", news, now.Card.Setup)
			}
		}
	}
	must(use(map[string]MCPRoles{levels: {Lead: true}}))
	after("The Lead can use levels now.", false, false, false)
	must(use(map[string]MCPRoles{levels: both}))
	after("The workers can use levels now.", true, false, false)
	must(use(map[string]MCPRoles{}))
	after("This project can't use levels any more.", false, false, false)
	must(st.SaveMCPOAuth(ctx, tasks, target, nil))
	must(use(map[string]MCPRoles{tasks: both}))
	after("This project can't use levels any more.", false, false, false) // it still needs the sign-in
	must(st.SaveMCPOAuth(ctx, tasks, target, &MCPOAuthCredentials{Token: oauth2.Token{AccessToken: "synthetic-access-secret"}}))
	after("This project can use tasks now.", false, true, false)
	must(st.SaveMCPOAuth(ctx, tasks, target, nil))
	after("This project can't use tasks any more.", false, false, false)
	must(use(map[string]MCPRoles{levels: both})) // no news of tasks, which was lost already
	after("This project can use levels now.", true, false, false)
	must(st.RemoveMCPServer(ctx, levels))
	after("This project can't use levels any more.", false, false, false)
}
