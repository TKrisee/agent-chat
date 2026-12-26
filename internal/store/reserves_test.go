package store

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestProviderReservesUpdatePerProviderAndKeepOtherPreferences(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)
	defaults, err := st.Settings(ctx)
	if err != nil || !maps.Equal(defaults.ReservePct, map[string]int{"codex": 5, "claude": 5}) {
		t.Fatalf("defaults=%+v %v", defaults.ReservePct, err)
	}
	_, err = st.db.ExecContext(ctx, "INSERT INTO operator_settings(id,data) VALUES(1,?)",
		[]byte(`{"reservePct":{"codex":19,"claude":19},"workerLimit":7,"keepAwake":false}`))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.Settings(ctx)
	if err != nil || !maps.Equal(stored.ReservePct, map[string]int{"codex": 19, "claude": 19}) || !stored.CheckUpdates {
		t.Fatalf("stored=%+v checkUpdates=%v %v", stored.ReservePct, stored.CheckUpdates, err)
	}
	off := false
	if quiet, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{CheckUpdates: &off}, nil); err != nil || quiet.CheckUpdates {
		t.Fatalf("update checks not switched off: %v %v", quiet.CheckUpdates, err)
	}
	saved, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{ReservePct: map[string]int{"claude": 0}}, nil)
	if err != nil || !maps.Equal(saved.ReservePct, map[string]int{"codex": 19, "claude": 0}) || saved.WorkerLimit != 7 || saved.KeepAwake {
		t.Fatalf("partial update lost preferences: %+v %v", saved, err)
	}
	if _, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{ReservePct: map[string]int{"codex": 101}}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid reserve accepted: %v", err)
	}
	final, err := st.Settings(ctx)
	if err != nil || !maps.Equal(final.ReservePct, saved.ReservePct) {
		t.Fatalf("failed update persisted: %+v %v", final.ReservePct, err)
	}
}

func TestProjectFolderPreferenceAndVerifiedLaunch(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for typed, want := range map[string]string{" ~/Agent Projects ": filepath.Join(home, "Agent Projects"), "relative": "", filepath.VolumeName(home) + string(filepath.Separator): ""} {
		settings, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{ProjectsDir: &typed}, nil)
		if (want == "") != errors.Is(err, ErrInvalid) || (want != "" && settings.ProjectsDir != want) {
			t.Fatalf("project folder %q: %+v %v", typed, settings.ProjectsDir, err)
		}
	}
	folder := t.TempDir()
	settings, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{ProjectsDir: &folder}, nil)
	if err != nil || settings.ProjectsDir != folder {
		t.Fatalf("project folder preference: %+v %v", settings, err)
	}
	project, _, err := st.CreateProject(ctx, "", ProjectInput{Name: "Project", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	input := DeliveryInput{ProjectID: project.ID, Commit: "commit",
		Title: "Ready", Text: "Ready to try.", Milestone: 1, Total: 1}
	exit := 0
	input.Check = &CheckSummary{TreeID: input.Commit, Passed: true, ExitCode: &exit}
	if _, err := st.SaveDelivery(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ProjectLaunchTarget(ctx, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a delivery without a launch offered one: %v", err)
	}
	input.Commit = "second"
	input.Check.TreeID = input.Commit
	input.Launch = &LaunchSpec{Kind: "run", Command: []string{"node", "server.js"}, URL: "http://example.invalid:8000/"}
	if _, err := st.SaveDelivery(ctx, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("non-loopback launch accepted: %v", err)
	}
	input.Launch.URL = "http://127.0.0.1:8000/"
	if _, err := st.SaveDelivery(ctx, input); err != nil {
		t.Fatal(err)
	}
	latest, err := st.ProjectLaunchTarget(ctx, project.ID)
	if err != nil || latest.Spec == nil || latest.Spec.Kind != "run" {
		t.Fatalf("wrong checked launch: %+v %v", latest, err)
	}
}

func TestFreeFloorCanBeSetAndClearedIndependently(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)
	limit := 7
	fixed, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{FreeFloorGB: []byte("50"), WorkerLimit: &limit}, nil)
	if err != nil || fixed.FreeFloorGB == nil || *fixed.FreeFloorGB != 50 || fixed.WorkerLimit != limit {
		t.Fatalf("floor or worker limit did not persist: %+v %v", fixed, err)
	}
	for _, invalid := range []string{"11", "10.5", "\"20\""} {
		if _, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{FreeFloorGB: []byte(invalid)}, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid floor %q accepted: %v", invalid, err)
		}
	}
	saved, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{}, nil)
	if err != nil || saved.FreeFloorGB == nil || *saved.FreeFloorGB != 50 {
		t.Fatalf("omitted floor changed: %+v %v", saved, err)
	}
	cleared, err := st.UpdateSettingsWithCatalog(ctx, SettingsPatch{FreeFloorGB: []byte("null")}, nil)
	if err != nil || cleared.FreeFloorGB != nil || cleared.WorkerLimit != limit {
		t.Fatalf("cleared floor lost other prefs: %+v %v", cleared, err)
	}
}
