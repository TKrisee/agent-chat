package store

import (
	"path/filepath"
	"testing"
)

func TestMultiFolderLaunchResolvesExactDeliveredMember(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	base := t.TempDir()
	main, extra := filepath.Join(base, "main"), filepath.Join(base, "app")
	project, _, err := s.CreateProject(ctx, "", ProjectInput{Name: "Project", Folder: main})
	if err != nil {
		t.Fatal(err)
	}
	project, err = s.AddProjectFolder(ctx, project.ID, extra, "/git/app", "/git/main")
	if err != nil {
		t.Fatal(err)
	}
	app := project.Folders[1]
	code := 0
	input := DeliveryInput{ProjectID: project.ID, Commit: "main-commit",
		Title: "Both folders", Milestone: 1, Total: 2, Check: &CheckSummary{Passed: true, TreeID: "whole-vector", ExitCode: &code},
		Launch:  &LaunchSpec{Kind: "open", Folder: app.ID, Path: "index.html"},
		Folders: []DeliveryFolder{{ID: MainFolderID, Path: main, Commit: "main-commit"}, {ID: app.ID, Path: extra, Commit: "app-commit"}},
	}
	if _, err = s.SaveDelivery(ctx, input); err != nil {
		t.Fatal(err)
	}
	target, err := s.ProjectLaunchTarget(ctx, project.ID)
	if err != nil || target.Folder != extra || target.Spec.Folder != app.ID {
		t.Fatalf("wrong launch target %+v %v", target, err)
	}
}

func TestRunPreviewShowsTheExactCommand(t *testing.T) {
	for want, argv := range map[string][]string{
		`npm start`:                        {"npm", "start"},
		`sh -c "npm start && rm -rf ~"`:    {"sh", "-c", "npm start && rm -rf ~"},
		`node "" "\u202esj.revres" "a\"b"`: {"node", "", "\u202esj.revres", `a"b`},
	} {
		if got := (LaunchTarget{Spec: &LaunchSpec{Kind: "run", Command: argv}}).Preview().Command; got != want {
			t.Errorf("%q shows as %s, want %s", argv, got, want)
		}
	}
}

func TestLaunchShapeIsAFileOrALocalPort(t *testing.T) {
	run := func(url string) LaunchSpec {
		return LaunchSpec{Kind: "run", Command: []string{"npm", "start"}, URL: url}
	}
	for _, tc := range []struct {
		spec LaunchSpec
		ok   bool
	}{
		{LaunchSpec{Kind: "open", Path: "site/index.html"}, true},
		{run("http://127.0.0.1:8080"), true},
		{LaunchSpec{Kind: "open", Path: "/etc/passwd"}, false},
		{LaunchSpec{Kind: "open", Path: "."}, false},
		{LaunchSpec{Kind: "open", Path: "site/.Git/config"}, false},
		{run("http://[::1]:8080"), false},
		{run("http://localhost:8080"), false},
		{run("https://127.0.0.1:8080"), false},
		{run("http://127.0.0.1:80"), false},
		{LaunchSpec{Kind: "run", URL: "http://127.0.0.1:8080"}, false},
		{LaunchSpec{Kind: "serve", Path: "index.html"}, false},
	} {
		if err := ValidateLaunch(tc.spec); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.spec, err)
		}
	}
}
