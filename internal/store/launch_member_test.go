package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestMultiFolderLaunchResolvesExactDeliveredMember(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := t.TempDir()
	main, extra := filepath.Join(base, "main"), filepath.Join(base, "app")
	project, channel, err := s.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: main})
	if err != nil {
		t.Fatal(err)
	}
	project, err = s.AddProjectFolder(ctx, OperatorID, project.ID, extra, "/git/app", "/git/main")
	if err != nil {
		t.Fatal(err)
	}
	app := project.Folders[1]
	code := 0
	input := DeliveryInput{ProjectID: project.ID, ChannelID: channel.ID, RequesterID: OperatorID, Folder: main, Commit: "main-commit",
		Title: "Both folders", Milestone: 1, Total: 2, Check: &CheckSummary{Passed: true, TreeID: "whole-vector", ExitCode: &code},
		Launch:  &LaunchSpec{Kind: "open", Folder: app.ID, Path: "index.html"},
		Folders: []DeliveryFolder{{ID: MainFolderID, Path: main, Commit: "main-commit"}, {ID: app.ID, Path: extra, Commit: "app-commit"}},
	}
	input.Folders[1].Pending = true
	if _, err = s.SaveDelivery(ctx, OperatorID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pending launch accepted: %v", err)
	}
	input.Folders[1].Pending = false
	if _, err = s.SaveDelivery(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	target, err := s.ProjectLaunchTarget(ctx, OperatorID, project.ID)
	if err != nil || target.Folder != extra || target.Commit != "app-commit" || target.Spec.Folder != app.ID {
		t.Fatalf("wrong launch target %+v %v", target, err)
	}
	input.Milestone = 2
	input.Folders[1].Pending = true
	if err = s.SavePartialDelivery(ctx, OperatorID, input, "next"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ProjectLaunchTarget(ctx, OperatorID, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("older launch was visible after partial delivery: %v", err)
	}
}
