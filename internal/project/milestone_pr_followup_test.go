package project

import (
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// The Lead is offered the open pull requests that still are as the app left
// them. A follow-up updates and merges the same one, and never writes its
// title and description again, which the operator may have edited.
func TestPRFollowUpKeepsItsPullRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, state := mergeTestProject(t)
	parent, child := stackedPRs()
	repo := workspace.Project{CommonDir: "app"}
	state.Repository = repo
	state.BranchHistory = map[string][]milestoneBranchRecord{"app": {parent, child}}
	merged, moved := *parent.PR, *child.PR
	merged.State, moved.HeadSHA = "MERGED", strings.Repeat("e", 40)
	reads := map[string]githubpr.PullRequest{"example/app#1": merged, "example/app#2": moved}
	var writes []string
	engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: milestonePRFixture{reads: reads, calls: &writes, checks: githubpr.ChecksPassed}})
	if offered, prompt := engine.offerMilestoneFollowUps(ctx, state); len(offered) != 0 || prompt != "" {
		t.Fatalf("a merged pull request or one somebody else changed was offered: %v", offered)
	}
	reads["example/app#2"] = *child.PR
	if offered, prompt := engine.offerMilestoneFollowUps(ctx, state); len(offered) != 1 || !offered["example/app#2"] || !strings.Contains(prompt, "example/app#2") {
		t.Fatalf("the open pull request was not offered: %v", offered)
	}
	update := child.Branch
	update.Candidate, update.Previous, update.Base = strings.Repeat("c", 40), child.Branch.Candidate, "main"
	updated := *child.PR
	updated.HeadSHA, updated.Base = update.Candidate, "main"
	reads["example/app#2"] = updated
	push := true
	d := workspace.Delivery{Candidate: update.Candidate, Branches: []workspace.MilestoneBranch{update}}
	if err := engine.completeMilestonePush(ctx, state, repo, &d, &review{Summary: "Fixes the review", Push: &push}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(writes, ","); got != "merge example/app#2@c into main" {
		t.Fatalf("GitHub writes %q", got)
	}
	if history := state.BranchHistory["app"]; len(history) != 2 || history[1].Branch != update || !history[1].PR.Merged() {
		t.Fatalf("the follow-up did not update its branch's record: %+v", history)
	}
}

// The Lead's review.push decides a follow-up as well: false keeps the
// update on its local branch, with nothing pushed, merged or set to
// auto-merge on GitHub.
func TestPRFollowUpWithPushFalseStaysLocal(t *testing.T) {
	t.Parallel()
	db, s := mergeTestProject(t)
	previous, _ := stackedPRs()
	repo := workspace.Project{CommonDir: "app"}
	s.Repository = repo
	s.BranchHistory = map[string][]milestoneBranchRecord{"app": {previous}}
	var calls []string
	service := milestonePRFixture{reads: map[string]githubpr.PullRequest{"example/app#1": *previous.PR}, calls: &calls}
	// No Workspaces: a push would have nothing to push with.
	engine := newEngine(Config{Skills: noSkills(t), Store: db, PullRequests: service})
	update := previous.Branch
	update.Candidate, update.Previous, update.Pushed = strings.Repeat("c", 40), previous.Branch.Candidate, false
	d := workspace.Delivery{Candidate: update.Candidate, Branches: []workspace.MilestoneBranch{update}}
	keep := false
	if err := engine.completeMilestonePush(t.Context(), s, repo, &d, &review{Summary: "Fixes the review", Push: &keep}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("push: false still wrote to GitHub: %v", calls)
	}
	if history := s.BranchHistory["app"]; len(history) != 1 || history[0].Branch.Pushed || history[0].Branch.Candidate != update.Candidate {
		t.Fatalf("the local follow-up was not recorded as a local branch: %+v", history)
	}
	if chatSays(t, db, s, "Merged pull request") || chatSays(t, db, s, "GitHub will merge") {
		t.Fatal("the chat reports a merge the Lead didn't ask for")
	}
}
