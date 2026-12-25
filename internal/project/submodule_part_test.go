package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// submodulePart is the provider of one worker that edits the scene and both
// submodules, and a Lead that reviews the changed submodules and accepts.
// roles records each session's role.
type submodulePart struct {
	roles []string
	push  *bool
	round int
	moved func() // the operator's commit while the worker runs
}

func (r *submodulePart) provider() scriptedRunner {
	return func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		r.roles = append(r.roles, opts.Role)
		push, round, moved := r.push, r.round, r.moved
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			switch opts.Role {
			case "worker":
				if _, checked := ctx.Value(workerRunCheckKey{}).(*workerCheckTool); opts.WritableRoot != opts.CWD || !checked {
					return nil, fmt.Errorf("worker did not receive the parent scope and check")
				}
				if _, err := os.Stat(filepath.Join(opts.CWD, "unused", ".git")); !os.IsNotExist(err) {
					return nil, fmt.Errorf("unused submodule was materialized")
				}
				edits := map[string]string{"scene.txt": "art/asset.txt audio/asset.txt\n", "art/asset.txt": "updated art\n", "audio/asset.txt": "updated audio\n"}
				if round == 2 {
					edits = map[string]string{"scene.txt": "Second scene revision\n", "art/asset.txt": "second art\n"}
				}
				for path, content := range edits {
					if err := os.WriteFile(filepath.Join(opts.CWD, path), []byte(content), 0600); err != nil {
						return nil, err
					}
				}
				if err := callRunCheck(ctx); err != nil {
					return nil, err
				}
				if moved != nil {
					moved()
				}
				return jsonTurn(workerReport{Status: "done", Summary: "The scene uses the updated assets."})
			case "lead":
				rereview := round == 2 && strings.HasPrefix(turn.Input, "Operator follow-up")
				if opts.WritableRoot != "" || !rereview && (!strings.Contains(turn.Input, "Submodule art: pointer") ||
					round != 2 && !strings.Contains(turn.Input, "Submodule audio: pointer")) {
					return nil, fmt.Errorf("lead did not receive the changed read-only submodule review entries")
				}
				accepted := &review{Milestone: 1, Revision: 1, Verdict: "accept", Summary: "The scene and assets are ready."}
				if round == 2 {
					accepted.Milestone, accepted.Revision = 2, 2
				}
				if push != nil {
					if !strings.Contains(turn.Input, "review.push") {
						return nil, fmt.Errorf("lead did not get milestone branch instructions")
					}
					name := "milestone/scene-and-assets"
					accepted.BranchName, accepted.Push = &name, push
				}
				return jsonTurn(leadTurn{Done: true, Review: accepted})
			}
			return nil, fmt.Errorf("unexpected role %s", opts.Role)
		}), nil
	}
}

// submoduleMilestone attaches a folder with three submodules and plans one
// part that changes the scene and two of them. It returns the submodules'
// commits.
func submoduleMilestone(t *testing.T, fake *submodulePart) (*Engine, *projectState, map[string]string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "project")
	pins := gittest.SubmoduleParent(t, parent, "art", "audio", "unused")
	plan, goal := initialPlan()
	plan.Parts = plan.Parts[:1]
	plan.Parts[0].Submodules, plan.Parts[0].Narrow = []string{"art", "audio"}, true
	plan.Parts[0].Check = checkSpec{Timeout: 20, Command: `test "$(cat art/asset.txt)" = "updated art" && test "$(cat audio/asset.txt)" = "updated audio" && test "$(cat scene.txt)" = "art/asset.txt audio/asset.txt"`}
	engine, state, _ := attachFolder(t, root, parent, plan, goal, fake.provider())
	return engine, state, pins
}

// The operator commits to their branch before the first candidate exists:
// Git re-applies the milestone onto it, the app checks it again and delivers
// the folder with the submodules the one worker changed.
func TestMilestoneReappliesWhenBranchMovesBeforeFirstCandidate(t *testing.T) {
	t.Parallel()
	fake := &submodulePart{}
	engine, state, pins := submoduleMilestone(t, fake)
	parent := state.Repository.Folder
	var checked []string
	engine.cfg.Checks = shellChecks{merged: func(r checks.Request) { checked = append(checked, r.TreeID) }}
	var operator string
	fake.moved = func() { operator = gittest.Commit(t, parent, gittest.Files{"operator.txt": "operator\n"}) }
	if err := engine.executeMilestone(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if !state.Done || strings.Join(fake.roles, ",") != "worker,lead" {
		t.Fatalf("expected one worker and one review: done=%v roles=%v", state.Done, fake.roles)
	}
	expectDelivered(t, parent, "operator.txt")
	if !slices.Contains(checked, gittest.Git(t, parent, "rev-parse", "HEAD")) || gittest.Git(t, parent, "rev-parse", "HEAD^") != operator {
		t.Fatalf("the re-applied milestone was not checked and delivered on the operator's commit: %v", checked)
	}
	for name, old := range pins {
		got := gittest.Git(t, filepath.Join(parent, name), "rev-parse", "HEAD")
		want := gittest.Git(t, parent, "rev-parse", "HEAD:"+name)
		if got != want || (got == old) != (name == "unused") {
			t.Fatalf("unexpected delivered gitlink for %s", name)
		}
	}
	if data, err := os.ReadFile(filepath.Join(parent, "scene.txt")); err != nil || string(data) != "art/asset.txt audio/asset.txt\n" {
		t.Fatalf("delivered parent scene missing: %v", err)
	}
}

// A milestone branch is pushed only when the review asks, a follow-up to its
// open pull request too. The operator's checkouts never move.
func TestMilestoneBranchesRequireExplicitPush(t *testing.T) {
	t.Parallel()
	for _, push := range []bool{false, true} {
		t.Run(fmt.Sprintf("push=%t", push), func(t *testing.T) {
			t.Parallel()
			testMilestonePush(t, push)
		})
	}
}

func testMilestonePush(t *testing.T, push bool) {
	ctx := t.Context()
	fake := &submodulePart{push: &push}
	engine, state, pins := submoduleMilestone(t, fake)
	parent := state.Repository.Folder
	remotes := map[string]string{}
	for _, path := range []string{"", "art", "audio", "unused"} {
		folder := filepath.Join(parent, path)
		remotes[path] = filepath.Join(filepath.Dir(parent), "bare-"+path+".git")
		gittest.Git(t, folder, "clone", "--quiet", "--bare", "--template=", folder, remotes[path])
		gittest.Git(t, folder, "remote", "add", "origin", remotes[path])
		gittest.Git(t, folder, "config", "branch.main.remote", "origin")
		gittest.Git(t, folder, "config", "branch.main.merge", "refs/heads/main")
	}
	pins[""] = gittest.Git(t, parent, "rev-parse", "HEAD")
	expectUnmoved := func() {
		t.Helper()
		for name, old := range pins {
			if got := gittest.Git(t, filepath.Join(parent, name), "rev-parse", "HEAD"); got != old {
				t.Fatalf("the checked-out folder %q moved", name)
			}
		}
	}
	allow := true
	if _, err := engine.cfg.Store.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{AllowPush: &allow}, nil); err != nil {
		t.Fatal(err)
	}
	if err := engine.executeMilestone(ctx, state); err != nil {
		t.Fatal(err)
	}
	if !state.Done || strings.Join(fake.roles, ",") != "worker,lead" {
		t.Fatalf("expected one worker and one review: done=%v roles=%v", state.Done, fake.roles)
	}
	expectUnmoved()
	ref := "refs/heads/milestone/scene-and-assets"
	candidate := gittest.Git(t, parent, "rev-parse", ref)
	history := state.BranchHistory[state.Repository.CommonDir]
	if len(history) != 3 {
		t.Fatalf("expected parent plus changed child branch history, got %d", len(history))
	}
	var parentRecord *milestoneBranchRecord
	for i := range history {
		branch := history[i].Branch
		if branch.Pushed != push {
			t.Fatalf("incorrect push receipt for %s", branch.Path)
		}
		remoteRefs := gittest.Git(t, remotes[branch.Path], "for-each-ref", "--format=%(objectname)", ref)
		if push && remoteRefs != branch.Candidate || !push && remoteRefs != "" {
			t.Fatalf("incorrect remote state for %s", branch.Path)
		}
		if branch.Path == "" {
			parentRecord = &history[i]
		} else if got := gittest.Git(t, parent, "rev-parse", candidate+":"+branch.Path); got != branch.Candidate {
			t.Fatalf("parent branch pointer did not include %s", branch.Path)
		}
	}
	if !push {
		return
	}
	if parentRecord == nil {
		t.Fatal("first pushed milestone receipt missing")
	}
	pr := githubpr.PullRequest{Number: 1, State: "OPEN", Head: parentRecord.Branch.Name,
		HeadSHA: parentRecord.Branch.Candidate, Base: parentRecord.Branch.Base}
	parentRecord.PR = &pr
	engine.cfg.PullRequests = milestonePRFixture{reads: map[string]githubpr.PullRequest{"/#1": pr}}
	next := state.Plan
	next.FollowUpPR = milestonePRSelection(*parentRecord)
	next.Revision, next.Milestone.Number = 2, 2
	next.Parts[0].Submodules = []string{"art"}
	next.Parts[0].Check.Command = `test "$(cat art/asset.txt)" = "second art" && test "$(cat audio/asset.txt)" = "updated audio" && test "$(cat scene.txt)" = "Second scene revision"`
	next.Parts[0].ReadSubmodules = []string{"audio"}
	state.Roadmap = append(state.Roadmap, next.Milestone)
	applyRevision(state, next)
	state.Done, state.Turns, state.Allowance = false, 0, 10
	fake.round = 2
	engine.releaseLead(state.ProjectID)
	if err := engine.executeMilestone(ctx, state); err != nil {
		t.Fatal(err)
	}
	got := gittest.Git(t, parent, "rev-parse", ref)
	if !state.Done || got == candidate || gittest.Git(t, remotes[""], "rev-parse", ref) != got || gittest.Git(t, parent, "rev-parse", got+"^") != candidate {
		t.Fatal("follow-up did not fast-forward the same app branch")
	}
	expectUnmoved()
	if pin := gittest.Git(t, parent, "rev-parse", got+":art"); gittest.Git(t, remotes["art"], "rev-parse", ref) != pin {
		t.Fatal("follow-up did not publish the same child branch before the parent pointer")
	}
}
