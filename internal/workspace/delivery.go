package workspace

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Combine prepares a detached candidate; the integration ref is unchanged
// until the caller checks the candidate and explicitly advances it.
func (m *Manager) Combine(ctx context.Context, project Project, partCommit string) (Integration, error) {
	return m.CombineAt(ctx, project, "", partCommit, nil)
}

// CombineAt replays a part in recorded detached scratch without changing the private ref.
func (m *Manager) CombineAt(ctx context.Context, project Project, base, partCommit string, record func(Worktree) error) (Integration, error) {
	if !objectID.MatchString(partCommit) {
		return Integration{}, ErrUnsafe
	}
	tree, err := m.PrepareRecorded(ctx, project, base, record)
	if err != nil {
		return Integration{}, err
	}
	result := Integration{Worktree: tree}
	result.Conflicts, err = m.apply(ctx, tree, partCommit)
	if err != nil {
		return result, err
	}
	result.Commit, err = m.commit(ctx, tree, "Integrate part")
	return result, err
}

// Resolve completes a scratch conflict after the worker edits the supplied
// paths. Git ref or index operations are never delegated to the worker.
func (m *Manager) Resolve(ctx context.Context, integration Integration, subject string) (Integration, error) {
	tree := integration.Worktree
	if len(integration.Conflicts) == 0 || integration.Commit != "" {
		return integration, ErrUnsafe
	}
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return integration, err
	}
	head, err := m.resolve(ctx, tree.Path, "HEAD")
	if err != nil {
		return integration, err
	}
	if head != tree.Base {
		return integration, ErrStale
	}
	if err := m.stage(ctx, tree, integration.Conflicts); err != nil {
		return integration, err
	}
	integration.Conflicts, err = m.conflicts(ctx, tree)
	if err != nil {
		return integration, err
	}
	if len(integration.Conflicts) != 0 {
		return integration, ErrConflict
	}
	integration.Commit, err = m.commit(ctx, tree, subject)
	return integration, err
}

func (m *Manager) apply(ctx context.Context, tree Worktree, oid string) ([]string, error) {
	if err := m.checkAttributes(ctx, tree.Project.Folder, oid); err != nil {
		return nil, err
	}
	if _, err := m.line(ctx, tree.Path, "cherry-pick", "--no-commit", oid); err != nil {
		paths, checkErr := m.conflicts(ctx, tree)
		if checkErr != nil {
			return nil, checkErr
		}
		if len(paths) != 0 {
			return paths, ErrConflict
		}
		return nil, err
	}
	return nil, nil
}

func (m *Manager) conflicts(ctx context.Context, tree Worktree) ([]string, error) {
	out, err := m.git(ctx, tree.Path, nil, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

// PrepareDelivery reapplies the internal interval onto the verified target tip
// in a scratch worktree. The caller checks this exact candidate before Publish.
func (m *Manager) PrepareDelivery(ctx context.Context, project Project, anchor, tip, subject string) (Delivery, error) {
	return m.PrepareDeliveryRecorded(ctx, project, anchor, tip, subject, nil)
}

func (m *Manager) PrepareDeliveryRecorded(ctx context.Context, project Project, anchor, tip, subject string, record func(Worktree) error) (Delivery, error) {
	delivery := Delivery{TargetRef: project.TargetRef, Anchor: anchor, Tip: tip}
	if err := m.verifyProject(ctx, project); err != nil {
		return delivery, err
	}
	if !objectID.MatchString(anchor) || !objectID.MatchString(tip) || strings.TrimSpace(subject) == "" {
		return delivery, ErrUnsafe
	}
	current, err := m.resolve(ctx, project.Folder, InternalRef)
	if err != nil {
		return delivery, err
	}
	if current != tip {
		return delivery, ErrStale
	}
	if _, err := m.line(ctx, project.Folder, "merge-base", "--is-ancestor", anchor, tip); err != nil {
		return delivery, fmt.Errorf("%w: published anchor must be an ancestor of the internal tip", ErrStale)
	}
	delivery.Parent, err = m.targetTip(ctx, project)
	if err != nil {
		return delivery, err
	}
	if err := m.targetClean(ctx, project); err != nil {
		return delivery, err
	}
	if delivery.Worktree, err = m.PrepareRecorded(ctx, project, delivery.Parent, record); err != nil {
		return delivery, err
	}
	net, err := m.line(ctx, project.Folder, "commit-tree", tip+"^{tree}", "-p", anchor, "-m", "Prepare milestone interval")
	if err != nil {
		return delivery, err
	}
	delivery.Conflicts, err = m.apply(ctx, delivery.Worktree, net)
	if err != nil {
		return delivery, err
	}
	delivery.Candidate, err = m.commit(ctx, delivery.Worktree, subject)
	return delivery, err
}

func (m *Manager) targetTip(ctx context.Context, project Project) (string, error) {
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

func (m *Manager) targetClean(ctx context.Context, project Project) error {
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_LOG"} {
		path, err := m.line(ctx, project.Folder, "rev-parse", "--path-format=absolute", "--git-path", marker)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%w: target has a Git operation in progress", ErrPending)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if configured, err := m.line(ctx, project.Folder, "config", "--bool", "--get", "core.sparseCheckout"); err == nil {
		if configured == "true" {
			return fmt.Errorf("%w: sparse checkout is not a verified delivery target", ErrPending)
		}
	} else if !exitCode(err, 1) {
		return err
	}
	index, err := m.git(ctx, project.Folder, nil, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for _, entry := range splitNUL(index) {
		if entry != "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return fmt.Errorf("%w: index has ignored worktree checks or sparse paths", ErrPending)
		}
	}
	index, err = m.git(ctx, project.Folder, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	if hasGitlink(index) {
		return fmt.Errorf("%w: submodules are not verified for delivery", ErrPending)
	}
	if err := m.checkAttributes(ctx, project.Folder, ""); err != nil {
		return err
	}
	clean, err := m.clean(ctx, project.Folder)
	if err != nil {
		return err
	}
	if !clean {
		return fmt.Errorf("%w: target worktree is dirty", ErrPending)
	}
	return nil
}

func hasGitlink(entries []byte) bool {
	for _, entry := range splitNUL(entries) {
		if strings.HasPrefix(entry, "160000 ") {
			return true
		}
	}
	return false
}

// DeliveryPaths returns the paths in the exact checked delivery, including
// deletions. A rename contributes its old and new paths to search.
func (m *Manager) DeliveryPaths(ctx context.Context, project Project, delivery Delivery) ([]string, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return nil, err
	}
	if delivery.TargetRef != project.TargetRef || !objectID.MatchString(delivery.Candidate) || !objectID.MatchString(delivery.Parent) {
		return nil, ErrUnsafe
	}
	if err := m.singleParent(ctx, project.Folder, delivery.Candidate, delivery.Parent); err != nil {
		return nil, err
	}
	out, err := m.git(ctx, project.Folder, nil, "diff-tree", "--no-commit-id", "--name-only", "--no-renames",
		"--no-ext-diff", "--no-textconv", "-r", "-z", delivery.Parent, delivery.Candidate, "--")
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

// Recover only reads Git. If the candidate is already on its intended branch,
// the caller can finish its durable receipt without publishing again.
func (m *Manager) Recover(ctx context.Context, project Project, delivery Delivery) (Publication, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return Publication{}, err
	}
	if delivery.TargetRef != project.TargetRef || !objectID.MatchString(delivery.Candidate) || !objectID.MatchString(delivery.Parent) {
		return Publication{}, ErrUnsafe
	}
	if err := m.singleParent(ctx, project.Folder, delivery.Candidate, delivery.Parent); err != nil {
		return Publication{}, err
	}
	tip, err := m.resolve(ctx, project.Folder, delivery.TargetRef)
	if exitCode(err, 128) {
		return Publication{Status: Pending, Reason: "target branch is missing"}, nil
	}
	if err != nil {
		return Publication{}, err
	}
	if tip == delivery.Candidate {
		return Publication{Status: Published}, nil
	}
	if tip != delivery.Parent {
		_, err := m.line(ctx, project.Folder, "merge-base", "--is-ancestor", delivery.Candidate, tip)
		if err == nil {
			return Publication{Status: Published}, nil
		}
		if !exitCode(err, 1) {
			return Publication{}, err
		}
		return Publication{Status: Pending, Reason: "target tip changed"}, nil
	}
	if _, err := m.targetTip(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	if err := m.targetClean(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	return Publication{Status: Ready}, nil
}

// Publish applies an exact previously checked candidate. The caller must hold
// its repo writer slot, preserve the intent, and verify the live plan revision.
func (m *Manager) Publish(ctx context.Context, project Project, delivery Delivery) (Publication, error) {
	result, err := m.Recover(ctx, project, delivery)
	if err != nil || result.Status != Ready {
		return result, err
	}
	if !project.AppCreated && (!attachmentID.MatchString(project.AttachmentID) ||
		project.FolderIdentity == "" || project.CommonIdentity == "") {
		return Publication{Status: Pending, Reason: "repository has no verified attachment authorization"}, nil
	}
	internal, err := m.resolve(ctx, project.Folder, InternalRef)
	if err != nil {
		return Publication{}, err
	}
	if internal != delivery.Tip {
		return Publication{Status: Pending, Reason: "internal tip changed"}, nil
	}
	if err := m.checkAttributes(ctx, project.Folder, delivery.Candidate); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	candidateEntries, err := m.git(ctx, project.Folder, nil, "ls-tree", "-r", "-z", delivery.Candidate)
	if err != nil {
		return Publication{}, err
	}
	if hasGitlink(candidateEntries) {
		return Publication{Status: Pending, Reason: "candidate adds unverified submodules"}, nil
	}
	// All heavier candidate checks happened above. Re-read the exact checkout
	// identity, worktree/index and bound branch tip just before invoking Git.
	if err := m.verifyProject(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	if err := m.targetClean(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	before, err := m.targetTip(ctx, project)
	if err != nil || before != delivery.Parent {
		return Publication{Status: Pending, Reason: "target changed just before publication"}, nil
	}
	if _, err := m.line(ctx, project.Folder, "merge", "--ff-only", "--no-overwrite-ignore", "--no-autostash", delivery.Candidate); err != nil {
		return Publication{Status: Pending, Reason: err.Error()}, nil
	}
	if err := m.verifyProject(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: "repository identity changed during publication; reconcile before retry"}, nil
	}
	tip, err := m.targetTip(ctx, project)
	if err != nil || tip != delivery.Candidate {
		return Publication{Status: Pending, Reason: "target changed during publication; reconcile before retry"}, nil
	}
	if err := m.targetClean(ctx, project); err != nil {
		return Publication{Status: Pending, Reason: "checkout changed during publication; reconcile before retry"}, nil
	}
	return Publication{Status: Published}, nil
}

// Squash represents an already-captured repair sequence as one net part
// commit on its original base without moving any reference.
func (m *Manager) Squash(ctx context.Context, tree Worktree, base, tip, subject string) (string, error) {
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return "", err
	}
	if !objectID.MatchString(base) || !objectID.MatchString(tip) || strings.TrimSpace(subject) == "" {
		return "", ErrUnsafe
	}
	head, err := m.resolve(ctx, tree.Path, "HEAD")
	if err != nil {
		return "", err
	}
	if head != tip {
		return "", ErrStale
	}
	if _, err := m.line(ctx, tree.Path, "merge-base", "--is-ancestor", base, tip); err != nil {
		return "", ErrStale
	}
	return m.line(ctx, tree.Path, "commit-tree", tip+"^{tree}", "-p", base, "-m", subject)
}
