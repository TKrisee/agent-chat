package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// milestonePRFixture is a fake GitHub. Reads come from reads; a merge is
// refused like GitHub does when the head moved, and every write is logged in
// calls.
type milestonePRFixture struct {
	reads  map[string]githubpr.PullRequest
	ensure func(context.Context, githubpr.Request) (githubpr.PullRequest, error)
	checks githubpr.Checks
	// mergeErr is what GitHub answers a merge with; nil goes ahead.
	mergeErr error
	// blocked: required checks haven't reported, so a merge turns auto-merge on.
	blocked bool
	// settles: the checks finish right after auto-merge is on, so GitHub merges.
	settles bool
	calls   *[]string
}

func prKey(repo githubpr.Repository, n int) string {
	return fmt.Sprintf("%s/%s#%d", repo.Owner, repo.Name, n)
}

func (f milestonePRFixture) log(format string, args ...any) {
	if f.calls != nil {
		*f.calls = append(*f.calls, fmt.Sprintf(format, args...))
	}
}

func (f milestonePRFixture) Read(_ context.Context, repo githubpr.Repository, n int) (githubpr.PullRequest, error) {
	pr, ok := f.reads[prKey(repo, n)]
	if !ok {
		return pr, githubpr.ErrRefused
	}
	return pr, nil
}

func (f milestonePRFixture) Ensure(ctx context.Context, req githubpr.Request) (githubpr.PullRequest, error) {
	if f.ensure == nil {
		return githubpr.PullRequest{}, errors.New("unexpected pull request creation")
	}
	pr, err := f.ensure(ctx, req)
	if err == nil && f.reads != nil {
		f.reads[prKey(req.Repository, pr.Number)] = pr
	}
	return pr, err
}

func (f milestonePRFixture) Checks(context.Context, githubpr.Repository, string) githubpr.Checks {
	return f.checks
}

func (f milestonePRFixture) Merge(_ context.Context, repo githubpr.Repository, pr githubpr.PullRequest, head string, wait bool) error {
	key := prKey(repo, pr.Number)
	live := f.reads[key]
	if live.HeadSHA != head {
		return githubpr.ErrRefused
	}
	if f.mergeErr != nil {
		return f.mergeErr
	}
	if wait || f.blocked {
		f.log("auto-merge %s@%s", key, head[:1])
	}
	if !wait && !f.blocked || f.settles {
		f.log("merge %s@%s into %s", key, head[:1], live.Base)
		live.State = "MERGED"
		f.reads[key] = live
	}
	return nil
}

func (f milestonePRFixture) Retarget(_ context.Context, repo githubpr.Repository, n int, base string) error {
	f.log("retarget %s to %s", prKey(repo, n), base)
	live := f.reads[prKey(repo, n)]
	live.Base = base
	f.reads[prKey(repo, n)] = live
	return nil
}

func (milestonePRFixture) Feedback(context.Context, githubpr.Repository, githubpr.PullRequest) (string, error) {
	return "", githubpr.ErrUnavailable
}

func mergeTestProject(t *testing.T) (*store.Store, *projectState) {
	t.Helper()
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, err := db.Send(ctx, store.SendInput{ClientID: "merge", ChannelID: store.ShopID, Text: "Prepare a milestone."})
	if err != nil {
		t.Fatal(err)
	}
	project, channel, err := db.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Merge", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	if _, err := db.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{AllowPush: &allow}, nil); err != nil {
		t.Fatal(err)
	}
	return db, &projectState{ProjectID: project.ID, ChannelID: channel.ID}
}

func chatSays(t *testing.T, db *store.Store, s *projectState, text string) bool {
	t.Helper()
	messages, err := db.FilterMessages(t.Context(), s.ChannelID, "", false, 0, 40)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if strings.Contains(m.Text, text) {
			return true
		}
	}
	return false
}

func TestPushedMilestoneOpensChildPRFirstAndCopiesItsLink(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, state := mergeTestProject(t)
	repo := workspace.Project{CommonDir: "fixture"}
	child := workspace.MilestoneBranch{Path: "art", Owner: "example", Repo: "art", Name: "release/try", Base: "main", Upstream: "main",
		Candidate: strings.Repeat("a", 40), Pushed: true}
	parent := workspace.MilestoneBranch{Owner: "example", Repo: "app", Name: "release/try", Base: "main", Upstream: "main",
		Candidate: strings.Repeat("b", 40), Pushed: true}
	state.Repository = repo
	state.Plan.Milestone.Title = "Scenes and assets"
	var posted, merged []string
	fixture := milestonePRFixture{reads: map[string]githubpr.PullRequest{}, calls: &merged, ensure: func(_ context.Context, req githubpr.Request) (githubpr.PullRequest, error) {
		posted = append(posted, req.Repository.Name)
		if req.Repository.Name == "app" && !strings.Contains(req.Body, "https://github.com/example/art/pull/1") {
			t.Fatalf("parent request did not link its child: %s", req.Body)
		}
		n := len(posted)
		head := parent.Candidate
		if req.Repository.Name == "art" {
			head = child.Candidate
		}
		return githubpr.PullRequest{Number: n, Head: req.Head, HeadSHA: head, Base: req.Base, State: "OPEN",
			URL: fmt.Sprintf("https://github.com/example/%s/pull/%d", req.Repository.Name, n)}, nil
	}}
	engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: fixture})
	d := workspace.Delivery{Candidate: parent.Candidate, Branches: []workspace.MilestoneBranch{child, parent}}
	push := true
	review := &review{Summary: "Adds the scene and assets", Push: &push}
	if err := engine.completeMilestonePush(ctx, state, repo, &d, review); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(posted, ","); got != "art,app" {
		t.Fatalf("incorrect PR order: %s", got)
	}
	if got := strings.Join(merged, ","); got != "merge example/art#1@a into main,merge example/app#2@b into main" {
		t.Fatalf("the lead's pushed pull requests were not merged child first: %s", got)
	}
	if err := engine.completeMilestonePush(ctx, state, repo, &d, review); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 2 {
		t.Fatal("retry attempted to open duplicates")
	}
	offline := workspace.Delivery{Candidate: strings.Repeat("c", 40), Branches: []workspace.MilestoneBranch{{
		Name: "release/manual", Owner: "example", Repo: "app", Base: "main", Upstream: "main", Candidate: strings.Repeat("c", 40), Pushed: true,
	}}}
	engine.cfg.PullRequests = githubpr.New(nil) // no GitHub sign-in: every call is unavailable
	if err := engine.completeMilestonePush(ctx, state, repo, &offline, review); err != nil {
		t.Fatal(err)
	}
	if !chatSays(t, db, state, "release/manual was pushed") {
		t.Fatal("manual pull request fallback was not posted")
	}
}

// The Lead pushed a checked milestone, so the app merges its pull
// request at the exact checked head, and GitHub does any waiting.
func TestLeadMergesItsCheckedMilestonePR(t *testing.T) {
	t.Parallel()
	sha, moved := strings.Repeat("a", 40), strings.Repeat("b", 40)
	branch := workspace.MilestoneBranch{Owner: "example", Repo: "app", Name: "first", Upstream: "main", Base: "main", Candidate: sha, Pushed: true}
	open := githubpr.PullRequest{Number: 1, URL: "https://github.com/example/app/pull/1", State: "OPEN", Head: "first", Base: "main", HeadSHA: sha}
	for _, c := range []struct {
		name     string
		live     func(githubpr.PullRequest) githubpr.PullRequest
		checks   githubpr.Checks
		mergeErr error
		blocked  bool
		settles  bool
		paused   bool
		calls    string
		says     string
	}{
		{name: "exact head merged", checks: githubpr.ChecksPassed, calls: "merge example/app#1@a into main", says: "Merged pull request"},
		{name: "moved head refused", live: func(p githubpr.PullRequest) githubpr.PullRequest { p.HeadSHA = moved; return p },
			checks: githubpr.ChecksPassed, says: "GitHub didn't merge pull request"},
		{name: "failed checks refused", checks: githubpr.ChecksFailed, says: "checks failed"},
		{name: "pending checks turn on auto-merge", checks: githubpr.ChecksPending, calls: "auto-merge example/app#1@a", says: "when its required checks pass"},
		{name: "pending checks GitHub can't wait for stay open", checks: githubpr.ChecksPending, mergeErr: githubpr.ErrRefused,
			says: "can't merge it automatically, so it stays open"},
		{name: "required checks not reported yet", checks: githubpr.ChecksNone, blocked: true,
			calls: "auto-merge example/app#1@a", says: "when its required checks pass"},
		{name: "checks that finish at once merge and say so", checks: githubpr.ChecksPending, settles: true,
			calls: "auto-merge example/app#1@a,merge example/app#1@a into main", says: "Merged pull request"},
		{name: "retargeted base refused", live: func(p githubpr.PullRequest) githubpr.PullRequest { p.Base = "release"; return p },
			checks: githubpr.ChecksPassed, says: "builds on the branch release, which isn't in main yet"},
		{name: "paused project waits", checks: githubpr.ChecksPassed, paused: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, s := mergeTestProject(t)
			live := open
			if c.live != nil {
				live = c.live(open)
			}
			var calls []string
			service := milestonePRFixture{reads: map[string]githubpr.PullRequest{"example/app#1": live}, checks: c.checks,
				mergeErr: c.mergeErr, blocked: c.blocked, settles: c.settles, calls: &calls}
			engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: service})
			pr := open
			entry := milestoneBranchRecord{Milestone: "first", PR: &pr, Branch: branch}
			if c.paused {
				s.Control = "pause"
			}
			s.BranchHistory = map[string][]milestoneBranchRecord{"app": {entry}}
			if err := engine.mergeStackedChildren(t.Context(), s, branch); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(calls, ","); got != c.calls {
				t.Fatalf("GitHub writes %q, want %q", got, c.calls)
			}
			if c.says != "" && !chatSays(t, db, s, c.says) {
				t.Fatalf("the chat doesn't say %q", c.says)
			}
		})
	}
}

// stackedPRs is the open pull request of a pushed milestone (#1, first,
// into main) and of the next milestone built on it (#2, second, into first).
func stackedPRs() (parent, child milestoneBranchRecord) {
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	parent = milestoneBranchRecord{Milestone: "first",
		PR:     &githubpr.PullRequest{Number: 1, URL: "https://github.com/example/app/pull/1", State: "OPEN", Head: "first", Base: "main", HeadSHA: first},
		Branch: workspace.MilestoneBranch{Owner: "example", Repo: "app", Name: "first", Upstream: "main", Base: "main", Candidate: first, Pushed: true}}
	child = milestoneBranchRecord{Milestone: "second",
		PR:     &githubpr.PullRequest{Number: 2, URL: "https://github.com/example/app/pull/2", State: "OPEN", Head: "second", Base: "first", HeadSHA: second},
		Branch: workspace.MilestoneBranch{Owner: "example", Repo: "app", Name: "second", Upstream: "main", Base: "first", Parent: first, Candidate: second, Pushed: true}}
	return parent, child
}

// A stacked pull request is retargeted to the upstream after its parent
// merges, then merged at its own checked head.
func TestStackedMilestonePRRetargetsAfterParentMerges(t *testing.T) {
	t.Parallel()
	db, s := mergeTestProject(t)
	parent, child := stackedPRs()
	s.BranchHistory = map[string][]milestoneBranchRecord{"app": {parent, child}}
	var calls []string
	service := milestonePRFixture{reads: map[string]githubpr.PullRequest{"example/app#1": *parent.PR, "example/app#2": *child.PR},
		checks: githubpr.ChecksPassed, calls: &calls}
	engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: service})

	if err := engine.mergeStackedChildren(t.Context(), s, child.Branch); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 || !chatSays(t, db, s, "builds on the branch first, which isn't in main yet") {
		t.Fatalf("a stacked pull request merged before its parent: %v", calls)
	}
	if err := engine.mergeStackedChildren(t.Context(), s, parent.Branch); err != nil {
		t.Fatal(err)
	}
	want := "merge example/app#1@a into main,retarget example/app#2 to main,merge example/app#2@b into main"
	if got := strings.Join(calls, ","); got != want {
		t.Fatalf("GitHub writes %q, want %q", got, want)
	}
}

// GitHub's auto-merge merged the parent of the final milestone's stacked pull
// request while the app was stopped: on startup the done project gets a pass
// that retargets and merges the child.
func TestStartupMergesStackedMilestonePRAfterParentAutoMerged(t *testing.T) {
	t.Parallel()
	db, s := mergeTestProject(t)
	s.Done = true
	parent, child := stackedPRs()
	s.BranchHistory = map[string][]milestoneBranchRecord{"app": {parent, child}}
	merged := *parent.PR
	merged.State = "MERGED"
	var calls []string
	service := milestonePRFixture{reads: map[string]githubpr.PullRequest{"example/app#1": merged, "example/app#2": *child.PR},
		checks: githubpr.ChecksPassed, calls: &calls}
	git, err := workspace.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.Repository, err = git.Create(t.Context(), filepath.Join(t.TempDir(), "app")); err != nil {
		t.Fatal(err)
	}
	engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: service, Workspaces: git})
	if err := engine.save(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- engine.Run(ctx) }()
	want := "retarget example/app#2 to main,merge example/app#2@b into main"
	waitFor(t, "the chat to say the stacked pull request merged", func() bool { return chatSays(t, db, s, "Merged pull request [#2]") })
	cancel()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ","); got != want {
		t.Fatalf("GitHub writes %q, want %q", got, want)
	}
}
