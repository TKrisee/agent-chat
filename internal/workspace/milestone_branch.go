package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// MilestoneBranch is a branch the app makes for a milestone, in the project
// or in the submodule at Path.
type MilestoneBranch struct {
	Path, Remote string
	Owner, Repo  string // on GitHub only
	// Upstream is the remote branch the operator's branch follows. Base is
	// the one this branch goes into: Upstream, or an earlier milestone branch
	// that isn't in it yet.
	Upstream, Base string
	// Name stays empty until the Lead names the reviewed candidate.
	Name              string
	Parent, Candidate string
	Pushed            bool
	// Previous is where a follow-up found its pull request's branch.
	Previous string `json:",omitempty"`
	// Merge marks an earlier branch that a follow-up continues: its commit
	// with the moved base merged in.
	Merge string `json:",omitempty"`
}

// follow makes b the branch prior already is, for a follow-up.
func (b *MilestoneBranch) follow(prior MilestoneBranch) {
	b.Name, b.Base, b.Previous = prior.Name, prior.Base, prior.Candidate
}

// MilestoneBase is where a milestone that goes on its own branch starts: the
// remote version of the checked-out branch, or the newest earlier milestone
// branch while that one isn't in it yet. A follow-up continues its pull
// request's branch in the project and in its submodules, and the project's
// base records the submodules' merged branches. previous holds the newest
// earlier milestone branch of each repository. Commits the base records for
// submodules are fetched from each submodule's upstream when missing.
func (m *Manager) MilestoneBase(ctx context.Context, p Project, previous []MilestoneBranch) (Onto, error) {
	onto := Onto{Previous: previous}
	b, err := m.upstream(ctx, p)
	if err != nil {
		return onto, err
	}
	var prior MilestoneBranch
	merged := map[string]string{}
	for _, earlier := range previous {
		if earlier.Path == "" {
			prior = earlier
		} else if earlier.Merge != "" && earlier.Merge != earlier.Candidate {
			merged[earlier.Path] = earlier.Merge
		}
	}
	if prior.Merge != "" {
		b.follow(prior)
		b.Parent = prior.Merge
	} else {
		if b.Parent, err = m.fetchBranch(ctx, p, b.Remote, b.Upstream); err != nil {
			return onto, err
		}
		if prior.Name != "" && !m.isAncestor(ctx, p.Folder, prior.Candidate, b.Parent) {
			b.Base, b.Parent = prior.Name, prior.Candidate
		}
	}
	if len(merged) != 0 {
		tree, err := m.treeWithLinks(ctx, p.Folder, b.Parent, merged)
		if err == nil {
			b.Parent, err = m.line(ctx, p.Folder, "commit-tree", tree, "-p", b.Parent, "-m", "Use the updated submodule pull request branches")
		}
		if err != nil {
			return onto, err
		}
	}
	links, err := m.boundLinks(ctx, p, b.Parent)
	if err != nil {
		return onto, err
	}
	for _, s := range p.Submodules {
		if _, err := m.resolve(ctx, s.Repository.Folder, links[s.Path]); err == nil {
			continue
		}
		child, err := m.upstream(ctx, s.Repository)
		if err == nil {
			_, err = m.fetchBranch(ctx, s.Repository, child.Remote, child.Upstream)
		}
		if err != nil {
			return onto, branchError(s.Path, err)
		}
	}
	onto.Branch = b
	return onto, nil
}

// milestoneBranches lists the delivery's branches, submodules first: each
// changed submodule's goes to that submodule's own upstream, stacked on or
// following up its earlier milestone branch, and the project's last.
func (m *Manager) milestoneBranches(ctx context.Context, d Delivery, onto Onto) ([]MilestoneBranch, error) {
	var out []MilestoneBranch
	for _, c := range d.Children {
		if c.Parent == c.Candidate {
			continue
		}
		b, err := m.upstream(ctx, c.Repository)
		if err != nil {
			return nil, branchError(c.Path, err)
		}
		b.Path, b.Parent, b.Candidate = c.Path, c.Parent, c.Candidate
		for _, prior := range onto.Previous {
			switch {
			case prior.Path != c.Path:
			case prior.Merge != "":
				b.follow(prior)
			case prior.Candidate == c.Parent:
				b.Base = prior.Name
			}
		}
		out = append(out, b)
	}
	b := onto.Branch
	b.Candidate = d.Candidate
	return append(out, b), nil
}

// NameDelivery gives the milestone's new branches the name the Lead chose
// for the reviewed candidate. A follow-up keeps its pull request's branch,
// and a submodule new to it gets a name of its own, because that repository
// can have a merged branch of the same name.
func (m *Manager) NameDelivery(ctx context.Context, p Project, d *Delivery, name string) error {
	branches := slices.Clone(d.Branches)
	parent := branches[len(branches)-1]
	for i := range branches {
		b := &branches[i]
		if b.Name != "" {
			continue
		}
		repo, err := milestoneRepository(p, *b)
		if err != nil {
			return err
		}
		b.Name = name
		if parent.Previous != "" {
			b.Name = parent.Name + "-" + b.Candidate[:12]
		}
		if _, err := m.line(ctx, repo.Folder, "check-ref-format", "refs/heads/"+b.Name); err != nil {
			return fmt.Errorf("%w: %q is not a valid Git branch name", ErrPending, b.Name)
		}
		taken, err := m.line(ctx, repo.Folder, "for-each-ref", "--count=1", "refs/heads/"+b.Name, "refs/remotes/"+b.Remote+"/"+b.Name)
		if err != nil {
			return err
		}
		if taken != "" {
			return fmt.Errorf("%w: the branch %s already exists; choose another name", ErrPending, b.Name)
		}
	}
	d.Branches = branches
	return nil
}

// moveBranch creates a milestone branch at its candidate, or moves it there.
// Git refuses a branch that is checked out or would lose commits.
func (m *Manager) moveBranch(ctx context.Context, mv move) error {
	_, err := m.line(ctx, mv.repo.Folder, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--no-write-fetch-head", ".", mv.to+":"+mv.ref)
	return branchError(mv.path, err)
}

// PrepareMilestoneMerge merges the pull request's moved base into its branch
// in a scratch checkout before the follow-up's workers start. On ErrConflict,
// Resolve completes it. A base the branch already contains returns the
// branch's own commit without a checkout.
func (m *Manager) PrepareMilestoneMerge(ctx context.Context, parent Project, prior MilestoneBranch) (Integration, error) {
	p, err := milestoneRepository(parent, prior)
	if err != nil {
		return Integration{}, err
	}
	base, err := m.fetchBranch(ctx, p, prior.Remote, prior.Base)
	if err != nil {
		return Integration{}, branchError(prior.Path, err)
	}
	if m.isAncestor(ctx, p.Folder, base, prior.Candidate) {
		return Integration{Commit: prior.Candidate}, nil
	}
	tree, err := m.Prepare(ctx, p, prior.Candidate)
	if err != nil {
		return Integration{}, err
	}
	result := Integration{Worktree: tree}
	if result.Conflicts, err = m.apply(ctx, tree, "merge", "--no-ff", "--no-commit", base); err != nil {
		return result, err
	}
	result.Commit, err = m.Commit(ctx, tree, "Merge updated pull request base")
	return result, err
}

// milestoneRepository is the repository a milestone branch is in: the
// project, or the attached submodule at its path.
func milestoneRepository(p Project, b MilestoneBranch) (Project, error) {
	for _, r := range repos(p) {
		if r.Path == b.Path {
			return r.Repository, nil
		}
	}
	return Project{}, errors.New("the milestone's submodule is no longer attached")
}
