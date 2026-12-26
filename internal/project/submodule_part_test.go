package project

import (
	"cmp"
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
)

// submodulePart is the provider of one worker that edits the scene and both
// submodules, and a Lead that reviews the changed submodules and accepts.
// roles records each session's role.
type submodulePart struct {
	roles []string
	round int
	moved func() // the operator's commit while the worker runs
}

func (r *submodulePart) provider() scriptedRunner {
	return func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		r.roles = append(r.roles, opts.Role)
		round, moved := r.round, r.moved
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

// Changed submodules go online before the project that records them.
func TestChangedSubmodulesAreMergedFirst(t *testing.T) {
	t.Parallel()
	engine, state, pins := submoduleMilestone(t, &submodulePart{})
	parent := state.Repository.Folder
	github := goOnline(t, engine, filepath.Dir(parent))
	for _, path := range []string{"", "art", "audio", "unused"} {
		folder, name := filepath.Join(parent, path), "example/"+cmp.Or(path, "app")+".git"
		sshRemote(t, github.root, folder, name)
		followOnline(t, folder, "ssh://git@github.com/"+name)
	}
	if err := engine.executeMilestone(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(github.merged, " "); !state.Done || got != "art#1 audio#2 app#3" && got != "audio#1 art#2 app#3" {
		t.Fatalf("merged %q", got)
	}
	if body := github.opened[2].Body; !strings.Contains(body, "https://github.com/example/") {
		t.Fatalf("the project's pull request doesn't link the submodule's: %s", body)
	}
	for name, old := range pins {
		online := filepath.Join(github.root, "example", name+".git")
		recorded := gittest.Git(t, filepath.Join(github.root, "example/app.git"), "rev-parse", "main:"+name)
		if gittest.Git(t, online, "merge-base", recorded, "main") != recorded || (recorded == old) != (name == "unused") {
			t.Fatalf("main records %s for %s, which isn't in its main", recorded, name)
		}
		if gittest.Git(t, filepath.Join(parent, name), "rev-parse", "HEAD") != recorded {
			t.Fatalf("the folder's %s isn't what is online", name)
		}
	}
}

// A submodule that changes again while the checks of its first change run goes
// online as a whole before the project records it.
func TestTheProjectNeverRecordsASubmoduleThatIsNotOnline(t *testing.T) {
	t.Parallel()
	engine, state, _ := submoduleMilestone(t, &submodulePart{})
	parent := state.Repository.Folder
	github := goOnline(t, engine, filepath.Dir(parent))
	github.checks = githubpr.ChecksPending
	for _, path := range []string{"", "art", "audio", "unused"} {
		folder, name := filepath.Join(parent, path), "example/"+cmp.Or(path, "app")+".git"
		sshRemote(t, github.root, folder, name)
		followOnline(t, folder, "ssh://git@github.com/"+name)
	}
	if err := engine.executeMilestone(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	integrateFiles(t, engine.cfg.Workspaces, state.Repository, gittest.Files{"art/more.txt": "more\n", "audio/more.txt": "more\n"}, "art", "audio")
	github.checks = githubpr.ChecksPassed
	engine.publish(t.Context(), state, func(step func() error) error { return step() })
	for _, name := range []string{"art", "audio"} {
		online := filepath.Join(github.root, "example", name+".git")
		recorded := gittest.Git(t, filepath.Join(github.root, "example/app.git"), "rev-parse", "main:"+name)
		if gittest.Git(t, online, "merge-base", recorded, "main") != recorded || gittest.Git(t, online, "show", "main:more.txt") != "more" {
			t.Fatalf("main records %s for %s, which isn't online; merged %q", recorded, name, github.merged)
		}
	}
}

// On other hosts the submodules and the project are all there on the app's
// branch, for the customer to merge.
func TestSubmodulesOnAnyGitHostAreAllPushed(t *testing.T) {
	t.Parallel()
	engine, state, _ := submoduleMilestone(t, &submodulePart{})
	parent := state.Repository.Folder
	goOnline(t, engine, filepath.Dir(parent))
	engine.cfg.PullRequests = noGitHub{t}
	for _, path := range []string{"", "art", "audio", "unused"} {
		folder, name := filepath.Join(parent, path), "example/"+cmp.Or(path, "app")+".git"
		sshRemote(t, filepath.Dir(parent), folder, name)
		followOnline(t, folder, "ssh://git@host.example/"+name)
	}
	if err := engine.executeMilestone(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"app": true, "art": true, "audio": true, "unused": false} {
		if there := gittest.Git(t, filepath.Join(filepath.Dir(parent), "example", name+".git"), "for-each-ref", "refs/heads/slop-machine") != ""; there != want {
			t.Errorf("%s is on the app's branch online: %t", name, there)
		}
	}
	if !state.BranchMode.Left {
		t.Error("the app doesn't look again whether it was merged")
	}
}
