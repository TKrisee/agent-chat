package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// noGitHub fails the test on any GitHub API call (only github.com
// remotes use it).
type noGitHub struct{ t *testing.T }

func (g noGitHub) Ensure(context.Context, githubpr.Request) (githubpr.PullRequest, error) {
	g.t.Error("GitHub Ensure called")
	return githubpr.PullRequest{}, githubpr.ErrRefused
}
func (g noGitHub) Read(context.Context, githubpr.Repository, int) (githubpr.PullRequest, error) {
	g.t.Error("GitHub Read called")
	return githubpr.PullRequest{}, githubpr.ErrRefused
}
func (g noGitHub) Checks(context.Context, githubpr.Repository, string) githubpr.Checks {
	g.t.Error("GitHub Checks called")
	return githubpr.ChecksPending
}
func (g noGitHub) Merge(context.Context, githubpr.Repository, githubpr.PullRequest, string, bool) error {
	g.t.Error("GitHub Merge called")
	return githubpr.ErrRefused
}
func (g noGitHub) Retarget(context.Context, githubpr.Repository, int, string) error {
	g.t.Error("GitHub Retarget called")
	return githubpr.ErrRefused
}
func (g noGitHub) Feedback(context.Context, githubpr.Repository, githubpr.PullRequest) (string, error) {
	g.t.Error("GitHub Feedback called")
	return "", githubpr.ErrRefused
}

// anyRemoteRunner is one worker that writes the milestone's file and runs
// its check, and a Lead that accepts and pushes when it is offered a branch.
func anyRemoteRunner(current *int) scriptedRunner {
	return func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		milestone := *current
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			switch opts.Role {
			case "worker":
				name := fmt.Sprintf("m%d.txt", milestone)
				if err := os.WriteFile(filepath.Join(opts.CWD, name), []byte("done\n"), 0600); err != nil {
					return nil, err
				}
				if err := callRunCheck(ctx); err != nil {
					return nil, err
				}
				return jsonTurn(workerReport{Status: "done", Summary: "Wrote " + name})
			case "lead":
				accepted := &review{Milestone: milestone, Revision: milestone, Verdict: "accept", Summary: "Milestone ready."}
				if strings.Contains(turn.Input, "review.branch_name") && strings.Contains(turn.Input, "review.push") {
					name, push := fmt.Sprintf("milestone/m%d", milestone), true
					accepted.BranchName, accepted.Push = &name, &push
				}
				return jsonTurn(leadTurn{Done: true, Review: accepted})
			}
			return nil, fmt.Errorf("unexpected role %s", opts.Role)
		}), nil
	}
}

type anyRemoteProject struct {
	engine *Engine
	state  *projectState
	fake   scriptedRunner
	// milestone is the milestone the fake works on
	milestone *int
	db        *store.Store
	folder    string
}

// newAnyRemoteProject attaches a one-commit repository. remote returns the
// remote URL to configure given the fixture root; nil is no remote.
func newAnyRemoteProject(t *testing.T, push bool, remote func(root string) string) anyRemoteProject {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "project")
	gittest.Repo(t, folder, gittest.Files{"README.md": "seed\n"})
	if remote != nil {
		url := remote(root)
		gittest.Git(t, folder, "remote", "add", "origin", url)
		gittest.Git(t, folder, "config", "branch.main.remote", "origin")
		gittest.Git(t, folder, "config", "branch.main.merge", "refs/heads/main")
	}
	plan, goal := initialPlan()
	plan.Parts = plan.Parts[:1]
	plan.Parts[0].Requirements, plan.Parts[0].Narrow = goal.Requirements, true
	plan.Parts[0].Check = checkSpec{Timeout: 20, Command: `test "$(cat m1.txt)" = done`}
	milestone := 1
	fake := anyRemoteRunner(&milestone)
	engine, state, db := attachFolder(t, root, folder, plan, goal, fake)
	engine.cfg.PullRequests = noGitHub{t}
	if _, err := db.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{AllowPush: &push}, nil); err != nil {
		t.Fatal(err)
	}
	return anyRemoteProject{engine: engine, state: state, fake: fake, milestone: &milestone, db: db, folder: folder}
}

// attachFolder attaches the Git folder under root as a project with plan,
// saved in its own store, and an engine that runs one worker at a time
// through provider.
func attachFolder(t *testing.T, root, folder string, plan plan, goal milestone, provider runner.Runner) (*Engine, *projectState, *store.Store) {
	t.Helper()
	ctx := t.Context()
	ws, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	repo := attachRepo(t, ws, folder)
	db, err := store.Open(filepath.Join(root, "state.sqlite3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, err := db.Send(ctx, store.SendInput{ClientID: "request", ChannelID: store.ShopID, Text: "Work on the project"})
	if err != nil {
		t.Fatal(err)
	}
	project, channel, err := db.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Project", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	state := &projectState{ProjectID: project.ID, ChannelID: channel.ID, Repository: repo,
		Plan: plan, Roadmap: []milestone{goal}, Members: []memberState{mainMember(repo, repo.InitialTip)}, Allowance: 10,
		Completed: map[string]partReceipt{}, Attempts: map[string]workspace.Worktree{}}
	engine := newEngine(Config{Skills: noSkills(t), Store: db, Workspaces: ws, ContextDir: root, WorkerLimit: 1, Checks: shellChecks{},
		Runner: &runner.Router{Providers: map[string]runner.Runner{"codex": provider}}})
	t.Cleanup(engine.closeLeads)
	if err := engine.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	return engine, state, db
}

func (p anyRemoteProject) run(t *testing.T) {
	t.Helper()
	if err := p.engine.executeMilestone(t.Context(), p.state); err != nil {
		t.Fatal(err)
	}
	if !p.state.Done {
		t.Fatalf("milestone %d did not finish", *p.milestone)
	}
}

// next starts a second milestone the way a Lead's revision does.
func (p anyRemoteProject) next(t *testing.T) {
	t.Helper()
	next := p.state.Plan
	next.Revision, next.Milestone.Number, next.Milestone.Title = 2, 2, "Second"
	next.Parts[0].Check.Command = `test "$(cat m1.txt m2.txt)" = "$(printf 'done\ndone')"`
	p.state.Roadmap = append(p.state.Roadmap, next.Milestone)
	applyRevision(p.state, next)
	p.state.Done, p.state.Turns, p.state.Allowance = false, 0, 10
	*p.milestone = 2
	p.engine.releaseLead(p.state.ProjectID)
}

func (p anyRemoteProject) chat(t *testing.T) string {
	t.Helper()
	messages, err := p.db.FilterMessages(t.Context(), p.state.ChannelID, "", false, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, m := range messages {
		all = append(all, m.Text)
	}
	return strings.Join(all, "\n")
}

// sshRemote serves ssh URLs from bare repositories under root through the
// repository's own core.sshCommand, the way any Git host is reached.
func sshRemote(t *testing.T, root, folder, path string) {
	t.Helper()
	script := filepath.Join(root, "fake-ssh")
	body := "#!/bin/sh\n# simple variant: $1 is the host, $2 the remote command\ncd '" + root + "' || exit 1\n" +
		"exec sh -c \"$(printf '%s' \"$2\" | sed -e \"s|^git-|git |\" -e \"s|'/|'|\")\"\n"
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(bare), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, root, "clone", "--quiet", "--bare", "--template=", folder, bare)
	gittest.Git(t, folder, "config", "core.sshCommand", script)
	gittest.Git(t, folder, "config", "ssh.variant", "simple")
}

// A milestone branch is pushed to any remote Git accepts, without GitHub.
func TestPushingToAnyGitHostNeedsNoGitHub(t *testing.T) {
	t.Parallel()
	var bare string
	p := newAnyRemoteProject(t, true, func(root string) string {
		sshRemote(t, root, filepath.Join(root, "project"), "team/app.git")
		bare = filepath.Join(root, "team/app.git")
		return "ssh://git@gitlab.example/team/app.git"
	})
	before := gittest.Git(t, p.folder, "rev-parse", "HEAD")
	p.run(t)
	first := gittest.Git(t, bare, "rev-parse", "refs/heads/milestone/m1")
	if got := gittest.Git(t, p.folder, "rev-parse", "refs/heads/milestone/m1"); got != first {
		t.Fatalf("pushed branch %s differs from the local one %s", first, got)
	}
	chat := p.chat(t)
	if !strings.Contains(chat, "milestone/m1") || !strings.Contains(chat, "Pushed") || strings.Contains(strings.ToLower(chat), "pull request") {
		t.Fatalf("chat does not say the branch was pushed, or mentions a pull request:\n%s", chat)
	}
	p.next(t)
	p.run(t)
	second := gittest.Git(t, bare, "rev-parse", "refs/heads/milestone/m2")
	if gittest.Git(t, bare, "rev-parse", second+"^") != first {
		t.Fatal("the second milestone did not stack on the first pushed branch")
	}
	if strings.Contains(strings.ToLower(p.chat(t)), "pull request") {
		t.Fatalf("chat mentions a pull request:\n%s", p.chat(t))
	}
	if gittest.Git(t, p.folder, "rev-parse", "HEAD") != before || gittest.Git(t, bare, "rev-parse", "refs/heads/main") != before {
		t.Fatal("pushing moved the operator's branch or the upstream")
	}
}

func TestLocalDeliveryWithoutRemoteOrPushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		push bool
		url  func(root string) string
	}{
		{"pushing on, no remote", true, nil},
		{"pushing on, branch without an upstream", true, func(string) string { return "https://github.com/example/app.git" }},
		{"pushing off, GitHub remote", false, func(string) string { return "https://github.com/example/app.git" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newAnyRemoteProject(t, tc.push, tc.url)
			if tc.push && tc.url != nil {
				gittest.Git(t, p.folder, "branch", "--unset-upstream")
			}
			before := gittest.Git(t, p.folder, "rev-parse", "HEAD")
			p.run(t)
			p.next(t)
			p.run(t)
			if gittest.Git(t, p.folder, "rev-parse", "HEAD^^") != before || gittest.Git(t, p.folder, "status", "--porcelain") != "" {
				t.Fatal("both milestones were not delivered into the operator's branch")
			}
			for _, name := range []string{"m1.txt", "m2.txt"} {
				if _, err := os.Stat(filepath.Join(p.folder, name)); err != nil {
					t.Fatal(err)
				}
			}
			if branches := gittest.Git(t, p.folder, "branch", "--list", "milestone/*"); branches != "" {
				t.Fatalf("local delivery made milestone branches: %s", branches)
			}
			if chat := strings.ToLower(p.chat(t)); strings.Contains(chat, "pull request") || strings.Contains(chat, "pushed") {
				t.Fatalf("local delivery talks about pushing:\n%s", chat)
			}
		})
	}
}
