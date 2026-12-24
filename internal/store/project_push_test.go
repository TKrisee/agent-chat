package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestProjectPushSettingsPersistOverridesAndPublishInheritedChanges(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "push.sqlite")
	db := openStore(t, path)
	first, _, err := db.CreateProject(ctx, "", ProjectInput{Name: "Inherited", Folder: filepath.Join(t.TempDir(), "inherit")})
	if err != nil || first.Push != PushInherit || first.PushAllowed {
		t.Fatalf("new project push settings: %v", err)
	}
	second, _ := newProject(t, db, "Override")
	denied := PushDenied
	if updated, err := db.UpdateProjectSettings(ctx, second.ID, nil, nil, nil, nil, &denied); err != nil || updated.Push != PushDenied || updated.PushAllowed {
		t.Fatalf("explicit denial: %v", err)
	}
	since, err := db.Sequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if settings, err := db.UpdateSettingsWithCatalog(ctx, SettingsPatch{AllowPush: &on}, nil); err != nil || !settings.AllowPush {
		t.Fatalf("global change: %v", err)
	}
	events, err := db.Events(ctx, since, 20)
	if err != nil || len(events) != 2 || events[0].Type != "settings.updated" || events[1].Type != "project.updated" {
		t.Fatalf("inherited update events: %v", err)
	}
	var updated Project
	if err := json.Unmarshal(events[1].Data, &updated); err != nil || updated.ID != first.ID || updated.Push != PushInherit || !updated.PushAllowed {
		t.Fatalf("inherited update payload: %v", err)
	}
	if allowed, err := db.ProjectPushAllowed(ctx, second.ID); err != nil || allowed {
		t.Fatalf("denial changed with global setting: %v", err)
	}
	inherited := PushInherit
	if updated, err := db.UpdateProjectSettings(ctx, second.ID, nil, nil, nil, nil, &inherited); err != nil || !updated.PushAllowed {
		t.Fatalf("set inherit: %v", err)
	}
	for _, invalid := range []string{"", "true", "Allow"} {
		if _, err := db.UpdateProjectSettings(ctx, first.ID, nil, nil, nil, nil, &invalid); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid push policy accepted")
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, path)
	snapshot, err := db.Snapshot(ctx)
	if err != nil || !snapshot.Settings.AllowPush || len(snapshot.Projects) != 2 || !snapshot.Projects[0].PushAllowed || !snapshot.Projects[1].PushAllowed {
		t.Fatalf("push preferences did not survive reopen: %v", err)
	}
	off, allowed := false, PushAllowed
	if _, err := db.UpdateProjectSettings(ctx, second.ID, nil, nil, nil, nil, &allowed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateSettingsWithCatalog(ctx, SettingsPatch{AllowPush: &off}, nil); err != nil {
		t.Fatal(err)
	}
	if yes, err := db.ProjectPushAllowed(ctx, second.ID); err != nil || !yes {
		t.Fatal("explicit allow did not override global off")
	}
	if yes, err := db.ProjectPushAllowed(ctx, first.ID); err != nil || yes {
		t.Fatal("inherited permission was not revoked")
	}
}
