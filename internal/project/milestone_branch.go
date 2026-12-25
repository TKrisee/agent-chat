package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// milestoneBranchMode is decided once per milestone, before any part runs:
// with pushing allowed and every folder's branch on a remote, the milestone
// goes on its own branch; otherwise it is delivered into the operator's
// branches. Members says per folder where it goes: the project's branch,
// still unnamed, at the base the workers start from, and the earlier
// milestone branches it builds on or follows up.
type milestoneBranchMode struct {
	Number  int
	Enabled bool
	Members map[string]workspace.Onto
}

// pushAllowed reads the project's push setting as it is now.
func (e *Engine) pushAllowed(ctx context.Context, s *projectState) bool {
	allowed, err := e.cfg.Store.ProjectPushAllowed(ctx, s.ProjectID)
	return err == nil && allowed
}

// prepareMilestoneMode decides at the start of a milestone where it goes and
// moves each folder's private ref to where its workers start.
func (e *Engine) prepareMilestoneMode(ctx context.Context, s *projectState) error {
	if s.BranchMode != nil && s.BranchMode.Number == s.Plan.Milestone.Number {
		return nil
	}
	own := e.pushAllowed(ctx, s)
	if !own && s.Plan.FollowUpPR != "" {
		return &accessNeed{access: "push"}
	}
	for _, member := range s.Members {
		own = own && e.cfg.Workspaces.HasUpstream(ctx, member.Repository)
	}
	mode := &milestoneBranchMode{Number: s.Plan.Milestone.Number, Enabled: own, Members: map[string]workspace.Onto{}}
	var misfits error
	for _, member := range s.Members {
		base, start, misfit, err := e.milestoneBase(ctx, s, &member, mode)
		if err != nil {
			return fmt.Errorf("%s: %w", member.Name, err)
		}
		misfits = errors.Join(misfits, misfit)
		if start != member.Anchor {
			tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
			if err == nil {
				err = e.cfg.Workspaces.Advance(ctx, member.Repository, tip, start)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", member.Name, err)
			}
		}
		s.setStart(member.ID, base, start)
	}
	s.BranchMode = mode
	if err := e.save(ctx, s); err != nil {
		return err
	}
	if misfits != nil {
		return &workFailure{cause: misfits}
	}
	return nil
}

// milestoneBase is where the milestone starts in one folder: base is where
// its own changes are measured from, start where the workers begin, with the
// operator's chosen commits carried on top. Delivered into the operator's
// branch, it starts where the last delivery left the folder; the operator's
// branch has their commits already. On its own branch it starts from the
// remote version of the operator's branch, the earlier unmerged milestone
// branch or the pull request it follows up, and the commits travel on it.
func (e *Engine) milestoneBase(ctx context.Context, s *projectState, member *memberState, mode *milestoneBranchMode) (base, start string, misfit, err error) {
	repo := member.Repository
	if !mode.Enabled {
		start, misfit, err = e.carryOperatorChanges(ctx, s, repo, member.Name, member.Anchor)
		return start, start, misfit, err
	}
	var previous []workspace.MilestoneBranch
	if member.ID == store.MainFolderID && s.Plan.FollowUpPR != "" {
		previous, err = e.followUpBranches(ctx, s, repo)
	} else {
		previous = e.previousMilestoneBranches(ctx, s.BranchHistory[repo.CommonDir])
	}
	if err != nil {
		return "", "", nil, err
	}
	onto, err := e.cfg.Workspaces.MilestoneBase(ctx, repo, previous)
	if err != nil {
		return "", "", nil, err
	}
	mode.Members[member.ID] = onto
	start, misfit, err = e.carryOperatorChanges(ctx, s, repo, member.Name, onto.Branch.Parent)
	return onto.Branch.Parent, start, misfit, err
}

// previousMilestoneBranches is the newest branch of the project and of each
// submodule, unless its pull request is merged.
func (e *Engine) previousMilestoneBranches(ctx context.Context, history []milestoneBranchRecord) []workspace.MilestoneBranch {
	var previous []workspace.MilestoneBranch
	seen := map[string]bool{}
	for i := len(history) - 1; i >= 0; i-- {
		entry := &history[i]
		if path := entry.Branch.Path; !seen[path] {
			seen[path] = true
			if !e.mergedPR(ctx, entry) {
				previous = append(previous, entry.Branch)
			}
		}
	}
	return previous
}

func (s *projectState) branchMilestone() bool {
	return s.BranchMode != nil && s.BranchMode.Number == s.Plan.Milestone.Number && s.BranchMode.Enabled
}

func milestoneBranchReviewPrompt(s *projectState) string {
	if !s.branchMilestone() {
		return "\nSet review.branch_name and review.push to null."
	}
	prompt := "\nOn acceptance name the milestone branch in review.branch_name. Use one descriptive Git branch name for this milestone."
	if name := s.BranchMode.Members[store.MainFolderID].Branch.Name; name != "" {
		prompt = "\nThis checked change updates the pull request of the branch " + name + ". Set review.branch_name to null."
	}
	return prompt + " Set launch to null because the operator's checked-out folder stays unchanged. Set review.push to true only if this checked milestone is ready to go in now: the app pushes the branch to the remote and, on GitHub, opens its pull request if it has none and merges it once the required checks pass. Set it to false to keep the branch local."
}

func milestoneBranchSummary(d workspace.Delivery) string {
	var lines []string
	for _, branch := range d.Branches {
		path := branch.Path
		if path == "" {
			path = "repository"
		}
		if branch.Pushed {
			lines = append(lines, fmt.Sprintf("Pushed %s branch %s.", path, branch.Name))
		} else {
			lines = append(lines, fmt.Sprintf("The %s branch %s is local; it was not pushed.", path, branch.Name))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(lines, "\n")
}

// milestoneBranchRecord is one branch the app made, in the project or in a
// submodule, as the app left it last.
type milestoneBranchRecord struct {
	// Milestone is the project's branch of the same milestone.
	Milestone string
	Branch    workspace.MilestoneBranch
	PR        *githubpr.PullRequest `json:",omitempty"`
}

// recordBranches keeps one record per branch, oldest first. A follow-up
// updates its branch's record.
func (s *projectState) recordBranches(repo workspace.Project, branches []workspace.MilestoneBranch) []milestoneBranchRecord {
	history := s.BranchHistory[repo.CommonDir]
	milestone := branches[len(branches)-1].Name
	for _, branch := range branches {
		if entry := findBranch(history, branch.Path, branch.Name); entry != nil {
			entry.Branch = branch
		} else {
			history = append(history, milestoneBranchRecord{Milestone: milestone, Branch: branch})
		}
	}
	if s.BranchHistory == nil {
		s.BranchHistory = map[string][]milestoneBranchRecord{}
	}
	s.BranchHistory[repo.CommonDir] = history
	return history
}

func findBranch(history []milestoneBranchRecord, path, name string) *milestoneBranchRecord {
	i := slices.IndexFunc(history, func(r milestoneBranchRecord) bool { return r.Branch.Path == path && r.Branch.Name == name })
	if i < 0 {
		return nil
	}
	return &history[i]
}

// submoduleBranches is the newest branch of each submodule in a milestone.
func submoduleBranches(history []milestoneBranchRecord, milestone string) []*milestoneBranchRecord {
	var out []*milestoneBranchRecord
	seen := map[string]bool{}
	for i := len(history) - 1; i >= 0; i-- {
		if entry := &history[i]; entry.Branch.Path != "" && entry.Milestone == milestone && !seen[entry.Branch.Path] {
			seen[entry.Branch.Path] = true
			out = append(out, entry)
		}
	}
	return out
}
