package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestExplicitlySkippedMergedCheckCanAuthorizeLatestManualLaunch(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "launch.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	folder := t.TempDir()
	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Fixture", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	input := DeliveryInput{ProjectID: project.ID, ChannelID: channel.ID, RequesterID: OperatorID, Folder: folder,
		Commit: "candidate", Title: "Ready", Milestone: 1, Total: 2, Launch: &LaunchSpec{Kind: "open", Path: "site/index.html"}}
	exit0, exit1 := 0, 1
	for _, test := range []struct {
		name    string
		skipped bool
		check   *CheckSummary
	}{
		{name: "unknown"},
		{name: "stale", check: &CheckSummary{TreeID: "previous", Passed: true, ExitCode: &exit0}},
		{name: "failed", check: &CheckSummary{TreeID: input.Commit, ExitCode: &exit1}},
		{name: "unknown exit", check: &CheckSummary{TreeID: input.Commit, Passed: true}},
		{name: "contradictory", skipped: true, check: &CheckSummary{TreeID: input.Commit, Passed: true, ExitCode: &exit0}},
	} {
		candidate := input
		candidate.MergedCheckSkipped, candidate.Check = test.skipped, test.check
		if _, err := st.SaveDelivery(ctx, OperatorID, candidate); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s launch allowed: %v", test.name, err)
		}
	}
	input.MergedCheckSkipped = true
	message, err := st.SaveDelivery(ctx, OperatorID, input)
	if err != nil || message.Card.Check != nil || !message.Card.MergedCheckSkipped {
		t.Fatalf("skipped delivery did not preserve truthful check state: %v", err)
	}
	target, err := st.ProjectLaunchTarget(ctx, OperatorID, project.ID)
	if err != nil || target.Commit != input.Commit || target.Spec == nil || !target.MergedCheckSkipped {
		t.Fatalf("skipped check lost latest manual launch: %+v %v", target, err)
	}

	// A later delivery with unknown evidence must never fall back to the
	// older launch or the historical static fallback.
	input.Commit, input.Milestone, input.MergedCheckSkipped, input.Launch = "newer", 2, false, nil
	if _, err := st.SaveDelivery(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ProjectLaunchTarget(ctx, OperatorID, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown latest delivery reused older launch: %v", err)
	}

	// A skipped receipt without an explicit spec never invents a fallback.
	input.Commit, input.MergedCheckSkipped = "newest", true
	if _, err := st.SaveDelivery(ctx, OperatorID, input); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ProjectLaunchTarget(ctx, OperatorID, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("skipped check invented a static launch: %v", err)
	}
}
