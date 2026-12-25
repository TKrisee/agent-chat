package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func branchRepo(branch workspace.MilestoneBranch) githubpr.Repository {
	return githubpr.Repository{Owner: branch.Owner, Name: branch.Repo}
}

// completeMilestonePush pushes a delivered milestone's branches when the
// Lead's review says so, opens their pull requests on GitHub and merges
// them. After a crash it runs again and finds what is done.
func (e *Engine) completeMilestonePush(ctx context.Context, s *projectState, repo workspace.Project, d *workspace.Delivery, review *review) error {
	if len(d.Branches) == 0 {
		return nil
	}
	push := review.Push != nil && *review.Push
	if push {
		if !e.pushAllowed(ctx, s) {
			return &accessNeed{access: "push"}
		}
		if err := e.cfg.Workspaces.PushMilestone(ctx, repo, d); err != nil {
			return err
		}
	}
	history := s.recordBranches(repo, d.Branches)
	if err := e.save(ctx, s); err != nil || !push {
		return err
	}
	for _, branch := range d.Branches {
		entry := findBranch(history, branch.Path, branch.Name)
		if branch.Owner == "" || entry.PR != nil {
			continue // not on GitHub, or a follow-up: its title and description are the operator's now
		}
		pr, err := e.cfg.PullRequests.Ensure(ctx, githubpr.Request{Repository: branchRepo(branch), Base: branch.Base, Head: branch.Name,
			Title: s.Plan.Milestone.Title, Body: milestonePRBody(review.Summary, branch, history)})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			_, err = e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
				ChannelID: s.ChannelID, ClientID: "manual-pr:" + branch.Owner + "/" + branch.Repo + ":" + branch.Name,
				Text: fmt.Sprintf("The branch %s was pushed. Open its pull request on GitHub.", branch.Name),
			})
		} else {
			entry.PR = &pr
			err = e.save(ctx, s)
		}
		if err != nil {
			return err
		}
	}
	return e.mergeStackedChildren(ctx, s, d.Branches...)
}

func milestonePRBody(summary string, branch workspace.MilestoneBranch, history []milestoneBranchRecord) string {
	if branch.Path != "" {
		return summary
	}
	children := ""
	for _, child := range submoduleBranches(history, branch.Name) {
		at := "branch " + child.Branch.Name
		if child.PR != nil {
			at = child.PR.URL
		}
		children += fmt.Sprintf("\n- %s: %s", child.Branch.Path, at)
	}
	if children != "" {
		summary += "\n\nSubmodule changes\n" + children
	}
	return summary
}

// readPR updates the record with the pull request as GitHub has it now.
func (e *Engine) readPR(ctx context.Context, entry *milestoneBranchRecord) error {
	pr, err := e.cfg.PullRequests.Read(ctx, branchRepo(entry.Branch), entry.PR.Number)
	if err == nil {
		entry.PR = &pr
	}
	return err
}

// mergedPR reports whether the branch's pull request was merged into the
// upstream, by the app or anyone else.
func (e *Engine) mergedPR(ctx context.Context, entry *milestoneBranchRecord) bool {
	if entry.PR == nil || !entry.PR.Merged() && e.readPR(ctx, entry) != nil {
		return false
	}
	return entry.PR.Merged() && entry.PR.Base == entry.Branch.Upstream
}

// openPR reports whether the branch's pull request is open at the commit the
// app left there.
func (e *Engine) openPR(ctx context.Context, entry *milestoneBranchRecord) bool {
	return entry.PR != nil && !entry.PR.Merged() && e.readPR(ctx, entry) == nil && entry.PR.Open() && entry.PR.HeadSHA == entry.Branch.Candidate
}

// stackedOpen reports an open pull request that still goes into an earlier
// milestone's branch.
func (r milestoneBranchRecord) stackedOpen() bool {
	return r.PR != nil && r.PR.Open() && r.PR.Base != r.Branch.Upstream
}

// unresolvedStack lets the run loop give a done project one pass per startup,
// so a parent GitHub merged while the app was stopped frees its child.
func (s *projectState) unresolvedStack() bool {
	for _, history := range s.BranchHistory {
		if slices.ContainsFunc(history, milestoneBranchRecord.stackedOpen) {
			return true
		}
	}
	return false
}

// mergeStackedChildren merges the pull requests of the branches just pushed,
// and the stacked ones whose parent has merged since, parents first.
func (e *Engine) mergeStackedChildren(ctx context.Context, s *projectState, pushed ...workspace.MilestoneBranch) error {
	for _, history := range s.BranchHistory {
		for i := range history {
			entry := &history[i]
			if entry.stackedOpen() || entry.PR != nil && slices.Contains(pushed, entry.Branch) {
				if err := e.mergeMilestonePR(ctx, s, history, entry); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// mergeMilestonePR carries out the Lead's decision to push a checked
// milestone: GitHub merges its pull request at exactly the checked commit
// into the upstream. GitHub's required checks and auto-merge do any waiting;
// the app never polls. Each outcome is said once in the chat.
func (e *Engine) mergeMilestonePR(ctx context.Context, s *projectState, history []milestoneBranchRecord, entry *milestoneBranchRecord) error {
	if e.parked(ctx, s) || !e.pushAllowed(ctx, s) || e.readPR(ctx, entry) != nil || !entry.PR.Open() {
		return nil
	}
	branch, github := entry.Branch, e.cfg.PullRequests
	repo, link := branchRepo(branch), fmt.Sprintf("[#%d](%s)", entry.PR.Number, entry.PR.URL)
	say := func(outcome, text string) error {
		_, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, Text: text,
			ClientID: fmt.Sprintf("pr-merge:%s@%s:%s", milestonePRSelection(*entry), branch.Candidate, outcome)})
		return err
	}
	if base := entry.PR.Base; base != branch.Upstream {
		if parent := findBranch(history, branch.Path, base); parent == nil || !e.mergedPR(ctx, parent) {
			return say("stacked", fmt.Sprintf("Pull request %s builds on the branch %s, which isn't in %s yet, so it stays open.", link, base, branch.Upstream))
		}
		if err := github.Retarget(ctx, repo, entry.PR.Number, branch.Upstream); err != nil {
			return say("retarget", fmt.Sprintf("The app couldn't move pull request %s to %s. Check it on GitHub.", link, branch.Upstream))
		}
		entry.PR.Base = branch.Upstream
	}
	checks := github.Checks(ctx, repo, branch.Candidate)
	if checks == githubpr.ChecksFailed {
		return say("failed", "GitHub checks failed on pull request "+link+", so the app didn't merge it.")
	}
	wait := checks == githubpr.ChecksPending
	err := github.Merge(ctx, repo, *entry.PR, branch.Candidate, wait)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil && wait:
		return say("open", "GitHub checks haven't all passed on pull request "+link+" and GitHub can't merge it automatically, so it stays open.")
	case err != nil:
		return say("open", "GitHub didn't merge pull request "+link+". Check it on GitHub.")
	case e.readPR(ctx, entry) != nil: // says whether GitHub merged it or will
		return say("unconfirmed", "The app asked GitHub to merge pull request "+link+" but couldn't confirm what GitHub did. Check it on GitHub.")
	case !entry.PR.Merged():
		return say("auto", "GitHub will merge pull request "+link+" when its required checks pass.")
	}
	return errors.Join(e.save(ctx, s), say("merged", fmt.Sprintf("Merged pull request %s into %s.", link, entry.PR.Base)))
}

// milestonePRSelection is how the Lead names a pull request it follows up.
func milestonePRSelection(entry milestoneBranchRecord) string {
	return fmt.Sprintf("%s/%s#%d", entry.Branch.Owner, entry.Branch.Repo, entry.PR.Number)
}

// offerMilestoneFollowUps gives the Lead the project's open pull requests,
// and GitHub's reviews and checks of the newest one, so it can act on them.
func (e *Engine) offerMilestoneFollowUps(ctx context.Context, s *projectState) (map[string]bool, string) {
	if !e.pushAllowed(ctx, s) {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	offered := map[string]bool{}
	var list, feedback string
	for _, entry := range slices.Backward(s.BranchHistory[s.Repository.CommonDir]) {
		if entry.Branch.Path != "" || !e.openPR(ctx, &entry) {
			continue
		}
		id := milestonePRSelection(entry)
		if len(offered) == 0 {
			if said, err := e.cfg.PullRequests.Feedback(ctx, branchRepo(entry.Branch), *entry.PR); err == nil {
				feedback = "\nGitHub reviews and checks for " + id + ":\n" + said
			}
		}
		offered[id] = true
		list += fmt.Sprintf("\n- %s (%s into %s)", id, entry.PR.Head, entry.PR.Base)
	}
	if len(offered) == 0 {
		return nil, ""
	}
	return offered, "\nFor requested fixes belonging to an offered app-owned pull request, use its exact identifier in plan.follow_up_pr. A separate change or a reply needs no selection. Offered open pull requests:" + list + feedback
}

// followUpBranches are the branches a follow-up to the plan's pull request
// continues: the project's, and those of the submodules its parts change
// whose own pull request is still open. When a base moved on, it is merged
// into its branch before the workers start, as one would by hand.
func (e *Engine) followUpBranches(ctx context.Context, s *projectState, repo workspace.Project) ([]workspace.MilestoneBranch, error) {
	history := s.BranchHistory[repo.CommonDir]
	i := slices.IndexFunc(history, func(r milestoneBranchRecord) bool {
		return r.Branch.Path == "" && r.PR != nil && milestonePRSelection(r) == s.Plan.FollowUpPR
	})
	if i < 0 || !e.openPR(ctx, &history[i]) {
		return nil, fmt.Errorf("the pull request %s was closed or changed on GitHub", s.Plan.FollowUpPR)
	}
	follow := []*milestoneBranchRecord{&history[i]}
	for _, child := range submoduleBranches(history, history[i].Branch.Name) {
		changes := slices.ContainsFunc(s.Plan.Parts, func(part partSpec) bool { return slices.Contains(part.Submodules, child.Branch.Path) })
		if changes && (child.PR == nil || e.openPR(ctx, child)) {
			follow = append(follow, child)
		}
	}
	var branches []workspace.MilestoneBranch
	for _, entry := range follow {
		branch := entry.Branch
		if entry.PR != nil {
			branch.Base = entry.PR.Base
		}
		var err error
		if branch.Merge, err = e.mergeMovedBase(ctx, s, repo, branch); err != nil {
			return nil, err
		}
		branches = append(branches, branch)
	}
	return branches, nil
}

// mergeMovedBase returns the branch's commit with its pull request's base
// merged in. A worker resolves conflicts.
func (e *Engine) mergeMovedBase(ctx context.Context, s *projectState, repo workspace.Project, branch workspace.MilestoneBranch) (string, error) {
	merged, err := e.cfg.Workspaces.PrepareMilestoneMerge(ctx, repo, branch)
	if !errors.Is(err, workspace.ErrConflict) {
		return merged.Commit, err
	}
	channel, err := e.open(ctx, merged.Worktree.Path, "conflict", "", "", true, turnScope{ProjectID: s.ProjectID, GitData: merged.Worktree.GitData()})
	if err != nil {
		return "", err
	}
	merged, err = e.resolveConflicts(ctx, s, channel, merged,
		"They come from the pull request's updated base branch. Preserve the pull request's changes and the new base.", "Merge the updated pull request base")
	return merged.Commit, err
}
