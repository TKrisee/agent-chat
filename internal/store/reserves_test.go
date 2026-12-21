package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestProviderReservesPreserveLegacyPreferences(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "reserve.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	defaults, err := st.Settings(ctx, OperatorID)
	if err != nil || defaults.ReservePct != (ProviderReserves{Codex: 5, Claude: 5}) {
		t.Fatalf("defaults=%+v %v", defaults.ReservePct, err)
	}
	_, err = st.db.ExecContext(ctx, "INSERT INTO operator_settings(principal,data) VALUES(?,?)", OperatorID,
		[]byte(`{"reservePct":19,"workerLimit":7,"keepAwake":false}`))
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := st.Settings(ctx, OperatorID)
	if err != nil || legacy.ReservePct != (ProviderReserves{Codex: 19, Claude: 19}) || !legacy.CheckUpdates {
		t.Fatalf("legacy=%+v checkUpdates=%v %v", legacy.ReservePct, legacy.CheckUpdates, err)
	}
	off := false
	if quiet, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{CheckUpdates: &off}); err != nil || quiet.CheckUpdates {
		t.Fatalf("update checks not switched off: %v %v", quiet.CheckUpdates, err)
	}
	zero := 0
	saved, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{ReservePct: &ProviderReservesPatch{Claude: &zero}})
	if err != nil || saved.ReservePct != (ProviderReserves{Codex: 19, Claude: 0}) || saved.WorkerLimit != 7 || saved.KeepAwake {
		t.Fatalf("partial update lost preferences: %+v %v", saved, err)
	}
	outside := 101
	if _, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{ReservePct: &ProviderReservesPatch{Codex: &outside}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid reserve accepted: %v", err)
	}
	final, err := st.Settings(ctx, OperatorID)
	if err != nil || final.ReservePct != saved.ReservePct {
		t.Fatalf("failed update persisted: %+v %v", final.ReservePct, err)
	}
}

func TestProjectFolderPreferenceAndVerifiedLaunch(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "launch.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	folder := t.TempDir()
	settings, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{ProjectsDir: &folder})
	if err != nil || settings.ProjectsDir != folder {
		t.Fatalf("project folder preference: %+v %v", settings, err)
	}
	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	input := DeliveryInput{ProjectID: project.ID, ChannelID: channel.ID, RequesterID: OperatorID, Folder: folder, Commit: "commit",
		Title: "Ready", Text: "Ready to try.", Milestone: 1, Total: 1}
	exit := 0
	input.Check = &CheckSummary{TreeID: input.Commit, Passed: true, ExitCode: &exit}
	if _, err := st.SaveDelivery(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	legacy, err := st.ProjectLaunchTarget(ctx, OperatorID, project.ID)
	if err != nil || legacy.LegacyStaticPath != "site/index.html" || legacy.Spec != nil {
		t.Fatalf("wrong legacy target: %+v %v", legacy, err)
	}
	input.Commit = "second"
	input.Check.TreeID = input.Commit
	input.Launch = &LaunchSpec{Kind: "run", Command: []string{"node", "server.js"}, URL: "http://example.invalid:8000/"}
	if _, err := st.SaveDelivery(ctx, OperatorID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("non-loopback launch accepted: %v", err)
	}
	input.Launch.URL = "http://127.0.0.1:8000/"
	if _, err := st.SaveDelivery(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	latest, err := st.ProjectLaunchTarget(ctx, OperatorID, project.ID)
	if err != nil || latest.Commit != "second" || latest.Spec == nil || latest.Spec.Kind != "run" {
		t.Fatalf("wrong checked launch: %+v %v", latest, err)
	}
}

func TestFreeFloorCanBeSetAndClearedIndependently(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "floor.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	limit := 7
	fixed, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{FreeFloorGB: []byte("50"), WorkerLimit: &limit})
	if err != nil || fixed.FreeFloorGB == nil || *fixed.FreeFloorGB != 50 || fixed.WorkerLimit != limit {
		t.Fatalf("floor or worker limit did not persist: %+v %v", fixed, err)
	}
	for _, invalid := range []string{"11", "10.5", "\"20\""} {
		if _, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{FreeFloorGB: []byte(invalid)}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid floor %q accepted: %v", invalid, err)
		}
	}
	saved, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{})
	if err != nil || saved.FreeFloorGB == nil || *saved.FreeFloorGB != 50 {
		t.Fatalf("omitted floor changed: %+v %v", saved, err)
	}
	cleared, err := st.UpdateSettings(ctx, OperatorID, SettingsPatch{FreeFloorGB: []byte("null")})
	if err != nil || cleared.FreeFloorGB != nil || cleared.WorkerLimit != limit {
		t.Fatalf("cleared floor lost other prefs: %+v %v", cleared, err)
	}
}
