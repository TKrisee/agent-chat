package workspace

import (
	"context"
	"fmt"
	"strings"
)

// ChildDelivery is a submodule's part of a delivery. Parent == Candidate
// means the milestone doesn't change it.
type ChildDelivery struct {
	Path              string
	Repository        Project
	Parent, Candidate string
}

// Onto is where a milestone that goes on its own branch is delivered: the
// project's branch, without its name yet, at the base the workers started
// from, and the earlier milestone branches its submodule branches may build
// on. Without it a delivery goes on the operator's checked-out branch.
type Onto struct {
	Branch   MilestoneBranch
	Previous []MilestoneBranch
}

// PrepareDelivery makes the milestone, the changes between anchor and tip,
// one commit on anchor in the project and in each submodule it changed, for
// the caller to review before Deliver. These are the files the workers
// checked. onto names the milestone's own branch, if it goes on one.
func (m *Manager) PrepareDelivery(ctx context.Context, project Project, anchor, tip, subject string, onto *Onto) (Delivery, error) {
	delivery := Delivery{TargetRef: project.TargetRef, Anchor: anchor, Tip: tip, Parent: anchor}
	err := m.makeCandidate(ctx, project, &delivery, subject, nil)
	if err == nil && onto != nil {
		delivery.Branches, err = m.milestoneBranches(ctx, delivery, *onto)
	}
	return delivery, err
}

// CatchUp puts a delivery's work on the operator's branches as they are now,
// after the operator moved one: the commit in each repository that moved goes
// onto its branch's tip. The caller checks the result again.
func (m *Manager) CatchUp(ctx context.Context, project Project, delivery Delivery, subject string) (Delivery, error) {
	onto := func(repo Project, base string) (string, error) {
		tip, err := m.TargetTip(ctx, repo)
		if err == nil && m.isAncestor(ctx, repo.Folder, tip, base) {
			return base, nil // the branch only has to move forward
		}
		return tip, err
	}
	var err error
	if delivery.Parent, err = onto(project, delivery.Anchor); err != nil {
		return delivery, err
	}
	return delivery, m.makeCandidate(ctx, project, &delivery, subject, onto)
}

func (m *Manager) makeCandidate(ctx context.Context, project Project, delivery *Delivery, subject string, onChild func(Project, string) (string, error)) error {
	if err := m.verifyProject(ctx, project); err != nil {
		return err
	}
	if err := m.verifyAttachedSubmodules(ctx, project); err != nil {
		return err
	}
	var err error
	delivery.Candidate, delivery.Children, err = m.put(ctx, project, delivery.Parent, delivery.Anchor, delivery.Tip, onChild, func(folder, files, parent string) (string, error) {
		if sign, _ := m.line(ctx, folder, "config", "--type=bool", "--get", "commit.gpgSign"); sign == "true" {
			return m.commitTree(ctx, folder, files, parent, subject, "-S")
		}
		return m.commitTree(ctx, folder, files, parent, subject)
	})
	return err
}

// ChangedSubmodules lists the submodules the delivery changes.
func (d Delivery) ChangedSubmodules() []string {
	var paths []string
	for _, c := range d.Children {
		if c.Parent != c.Candidate {
			paths = append(paths, c.Path)
		}
	}
	return paths
}

// TargetTip is the commit of the operator's checked-out branch.
func (m *Manager) TargetTip(ctx context.Context, project Project) (string, error) {
	branch, err := m.line(ctx, project.Folder, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || branch != project.TargetRef {
		return "", fmt.Errorf("%w: target branch is not checked out", ErrPending)
	}
	tip, err := m.resolve(ctx, project.Folder, project.TargetRef)
	if exitCode(err, 128) {
		return "", fmt.Errorf("%w: target branch has no initial commit", ErrPending)
	}
	return tip, err
}

// The states of a delivery, as Git shows them.
const (
	Delivered = "delivered"
	Moved     = "moved"
	Ready     = "ready"
)

// move is one branch a delivery moves to its candidate. A milestone branch
// moves from the commit from, or is new when that is empty. A checked-out
// branch moves from wherever it can fast-forward.
type move struct {
	repo       Project
	path, ref  string
	from, to   string
	checkedOut bool
}

// moves lists the branches a delivery moves, submodules first and the
// project last, since the project records its submodules' new commits: the
// checked-out branches, or the milestone branches once they are named.
func (d Delivery) moves(p Project) ([]move, error) {
	var out []move
	if len(d.Branches) != 0 {
		for _, b := range d.Branches {
			repo, err := milestoneRepository(p, b)
			if err != nil {
				return nil, err
			}
			if b.Name == "" {
				return nil, fmt.Errorf("%w: the milestone branch has no name yet", ErrPending)
			}
			out = append(out, move{repo: repo, path: b.Path, ref: "refs/heads/" + b.Name, from: b.Previous, to: b.Candidate})
		}
		return out, nil
	}
	for _, c := range d.Children {
		if c.Parent != c.Candidate {
			out = append(out, move{repo: c.Repository, path: c.Path, ref: c.Repository.TargetRef, to: c.Candidate, checkedOut: true})
		}
	}
	return append(out, move{repo: p, ref: p.TargetRef, to: d.Candidate, checkedOut: true}), nil
}

// at reads where the move's branch is, "" when there is no such branch, and
// whether it contains the candidate already.
func (m *Manager) at(ctx context.Context, mv move) (string, bool) {
	tip, err := m.resolve(ctx, mv.repo.Folder, mv.ref)
	if err != nil {
		return "", false
	}
	return tip, tip == mv.to || m.isAncestor(ctx, mv.repo.Folder, mv.to, tip)
}

// DeliveryState only reads Git. A delivery is Delivered once the project's
// branch contains its candidate, Moved when the operator's branch (or a
// submodule's) can't fast-forward to it any more, and Ready otherwise.
func (m *Manager) DeliveryState(ctx context.Context, project Project, d Delivery) (string, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	moves, err := d.moves(project)
	if err != nil {
		return "", err
	}
	if _, done := m.at(ctx, moves[len(moves)-1]); done {
		return Delivered, nil
	}
	for _, mv := range moves {
		switch tip, done := m.at(ctx, mv); {
		case done, mv.checkedOut && m.isAncestor(ctx, mv.repo.Folder, tip, mv.to), !mv.checkedOut && tip == mv.from:
		case mv.checkedOut:
			return Moved, nil
		default:
			return "", fmt.Errorf("%w: the branch %s already exists or moved", ErrPending, strings.TrimPrefix(mv.ref, "refs/heads/"))
		}
	}
	return Ready, nil
}

func (m *Manager) isAncestor(ctx context.Context, folder, commit, tip string) bool {
	_, err := m.line(ctx, folder, "merge-base", "--is-ancestor", commit, tip)
	return err == nil
}

// Deliver moves each branch that doesn't have its candidate yet, submodules
// first. A checked-out branch moves with `git merge --ff-only`, so Git
// refuses rather than overwrite anything. Running it again after a crash
// finishes what is left.
func (m *Manager) Deliver(ctx context.Context, project Project, d Delivery) error {
	moves, err := d.moves(project)
	if err != nil {
		return err
	}
	for _, mv := range moves {
		tip, done := m.at(ctx, mv)
		switch {
		case done:
			continue
		case mv.checkedOut && !m.isAncestor(ctx, mv.repo.Folder, tip, mv.to), !mv.checkedOut && tip != mv.from:
			return fmt.Errorf("%w: %s moved", ErrStale, mv.ref)
		case mv.checkedOut:
			if _, err := m.TargetTip(ctx, mv.repo); err != nil {
				return branchError(mv.path, err)
			}
			err = m.fastForward(ctx, mv)
		default:
			err = m.moveBranch(ctx, mv)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// fastForward is `git merge --ff-only`. When Git refuses, the error names
// the files Git names.
func (m *Manager) fastForward(ctx context.Context, mv move) error {
	_, err := m.line(ctx, mv.repo.Folder, "merge", "--ff-only", "--no-overwrite-ignore", "--no-autostash", mv.to)
	refused := &DeliveryRefusedError{}
	refused.addNamed(mv.path, err)
	if len(refused.Paths) != 0 {
		return refused
	}
	return err
}
