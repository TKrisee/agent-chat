package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileOnlyMigrationKeepsSettingsAndMCPGrants(t *testing.T) {
	t.Run("pre-profile-only", func(t *testing.T) { checkProfileAndWorkspaceMigration(t, true) })
	t.Run("v1.1.0", func(t *testing.T) { checkProfileAndWorkspaceMigration(t, false) })
}

func checkProfileAndWorkspaceMigration(t *testing.T, preProfile bool) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "profile.sqlite")
	original, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	project, _, err := original.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	servers, err := original.SaveMCPServers(ctx, "", map[string]MCPEdit{"fixture": {Command: "helper"}})
	if err != nil {
		t.Fatal(err)
	}
	id := servers[0].ID
	profile := "all_in"
	if _, err := original.UpdateProjectPreferences(ctx, OperatorID, project.ID, &profile, map[string]MCPRoles{id: {Lead: true}}); err != nil {
		t.Fatal(err)
	}

	// Remove the §43, §24, §46 and §50 fields before opening as a v1.1.0 database.
	if _, err := original.db.ExecContext(ctx, `
  DROP TABLE mcp_scrub_pending;
  DROP TABLE mcp_credential_cleanup;
  ALTER TABLE mcp_oauth DROP COLUMN credential_ref;
  DROP TABLE project_folders;
  DROP TABLE home_check_failures;
  ALTER TABLE projects DROP COLUMN checks_outside_sandbox;
  ALTER TABLE projects DROP COLUMN use_home_folder;
  ALTER TABLE projects DROP COLUMN warm_folders;
  PRAGMA user_version=13;
 `); err != nil {
		t.Fatal(err)
	}
	settings := `{"profile":"budget","reservePct":{"codex":5,"claude":8},"profiles":{"budget":{"models":["claude:haiku"],"disableCheapModel":true}}}`
	if preProfile {
		settings = strings.Replace(settings, `"profile":`, `"roles":{"lead":{"provider":"claude"}},"profile":`, 1)
		if _, err := original.db.ExecContext(ctx, `
   ALTER TABLE projects ADD COLUMN model_overrides BLOB;
   UPDATE projects SET model_overrides='{"lead":{"provider":"codex"}}';
   PRAGMA user_version=12;
  `); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := original.db.ExecContext(ctx, `
  INSERT INTO operator_settings(principal,data) VALUES(?,?);
  INSERT INTO events(channel_id,principal,type,data) VALUES(?,?,'settings.updated',?);
 `, OperatorID, settings, ShopID, OperatorID, settings); err != nil {
		t.Fatal(err)
	}

	if err := original.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	snapshot, err := db.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	budget := snapshot.Settings.Profiles["budget"]
	if snapshot.Settings.Profile != "budget" || snapshot.Settings.ReservePct.Claude != 8 || len(budget.Models) != 1 || budget.Models[0] != "claude:haiku" || !budget.DisableCheapModel {
		t.Fatalf("migration changed existing settings: %+v", snapshot.Settings)
	}
	if len(snapshot.Projects) != 1 || snapshot.Projects[0].Profile != "all_in" || !snapshot.Projects[0].MCPServers[id].Lead {
		t.Fatalf("migration changed project profile or MCP switches: %+v", snapshot.Projects)
	}
	if snapshot.Projects[0].ChecksOutsideSandbox || snapshot.Projects[0].UseHomeFolder || len(snapshot.Projects[0].WarmFolders) != 0 {
		t.Fatal("migration enabled workspace options on an existing project")
	}

	var raw string
	if err := db.db.QueryRowContext(ctx, "SELECT data FROM operator_settings WHERE principal=?", OperatorID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, `"roles"`) {
		t.Fatal("legacy role preferences survived in storage")
	}
	events, err := db.Events(ctx, OperatorID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(string(event.Data), `"roles"`) || strings.Contains(string(event.Data), `"modelOverrides"`) {
			t.Fatal("legacy preferences survived event replay")
		}
	}
	var legacyColumns int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('projects') WHERE name='model_overrides'").Scan(&legacyColumns); err != nil || legacyColumns != 0 {
		t.Fatalf("project role override column survived: count=%d, err=%v", legacyColumns, err)
	}
}
