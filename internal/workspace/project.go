package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var attachmentID = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (m *Manager) Create(ctx context.Context, folder string) (Project, error) {
	if !filepath.IsAbs(folder) || filepath.Clean(folder) == string(filepath.Separator) {
		return Project{}, ErrUnsafe
	}
	folder = filepath.Clean(folder)
	parent, err := canonicalDir(filepath.Dir(folder))
	if err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, parent, "rev-parse", "--is-inside-work-tree"); err == nil || !exitCode(err, 128) {
		return Project{}, fmt.Errorf("%w: new project must be outside an existing Git repository", ErrUnsafe)
	}
	folder = filepath.Join(parent, filepath.Base(folder))
	if err := os.Mkdir(folder, 0700); err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, folder, "init", "--initial-branch=main", "--template="); err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, folder, "commit", "--allow-empty", "-m", "Initialize Agent Chat project"); err != nil {
		return Project{}, err
	}
	project, err := m.Attach(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	project.AppCreated = true
	return project, nil
}

// Attach creates the private integration ref without staging any operator files.
func (m *Manager) Attach(ctx context.Context, folder string) (Project, error) {
	if !filepath.IsAbs(folder) {
		return Project{}, ErrUnsafe
	}
	folder, err := canonicalDir(folder)
	if err != nil {
		return Project{}, err
	}
	common, err := m.repoIdentity(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, folder, "show-ref", "--verify", "--quiet", InternalRef); err == nil {
		return Project{}, fmt.Errorf("%w: private integration ref already exists", ErrUnsafe)
	} else if !exitCode(err, 1) {
		return Project{}, err
	}

	target, err := m.line(ctx, folder, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || !strings.HasPrefix(target, "refs/heads/") || target == InternalRef {
		return Project{}, fmt.Errorf("%w: choose a local target branch before attaching", ErrPending)
	}
	oid, err := m.resolve(ctx, folder, target)
	if exitCode(err, 128) {
		tree, err := m.git(ctx, folder, nil, "mktree")
		if err != nil {
			return Project{}, err
		}
		oid, err = m.line(ctx, folder, "commit-tree", strings.TrimSpace(string(tree)), "-m", "Initialize private Agent Chat branch")
		if err != nil {
			return Project{}, err
		}
	} else if err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, folder, "update-ref", InternalRef, oid, strings.Repeat("0", len(oid))); err != nil {
		return Project{}, err
	}
	project := Project{Folder: folder, CommonDir: common, TargetRef: target, InitialTip: oid}
	if err := m.readProjectIdentities(&project); err != nil {
		return Project{}, err
	}
	return project, nil
}

// InspectExisting reads the exact repository root and its shared identity
// without writing a ref. A linked checkout or filesystem alias identifies the
// same project when its canonical common directory matches.
func (m *Manager) InspectExisting(ctx context.Context, folder string) (Project, error) {
	if !filepath.IsAbs(folder) {
		return Project{}, ErrUnsafe
	}
	actual, err := canonicalDir(folder)
	if err != nil {
		return Project{}, err
	}
	common, err := m.repoIdentity(ctx, actual)
	if err != nil {
		return Project{}, err
	}
	project := Project{Folder: actual, CommonDir: common}
	if err := m.readProjectIdentities(&project); err != nil {
		return Project{}, err
	}
	return project, nil
}

// PlanAttachment captures a clean existing checkout before the caller writes
// a durable intake intent. The supplied token identifies this exact operation.
func (m *Manager) PlanAttachment(ctx context.Context, folder, id string) (Project, error) {
	if !attachmentID.MatchString(id) {
		return Project{}, ErrUnsafe
	}
	project, err := m.InspectExisting(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	project.TargetRef, err = m.line(ctx, project.Folder, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || !strings.HasPrefix(project.TargetRef, "refs/heads/") || project.TargetRef == InternalRef {
		return Project{}, fmt.Errorf("%w: choose a local branch to attach", ErrPending)
	}
	project.InitialTip, err = m.targetTip(ctx, project)
	if err != nil {
		return Project{}, err
	}
	if err := m.targetClean(ctx, project); err != nil {
		return Project{}, err
	}
	if _, err := m.line(ctx, project.Folder, "show-ref", "--verify", "--quiet", InternalRef); err == nil {
		return Project{}, fmt.Errorf("%w: private integration ref already exists", ErrUnsafe)
	} else if !exitCode(err, 1) {
		return Project{}, err
	}
	project.AttachmentID = id
	return project, nil
}

// AttachExisting runs only after PlanAttachment is written durably. A replay
// may adopt the exact ref created by this intent, without moving another ref.
func (m *Manager) AttachExisting(ctx context.Context, project Project) error {
	if !attachmentID.MatchString(project.AttachmentID) || !objectID.MatchString(project.InitialTip) ||
		project.FolderIdentity == "" || project.CommonIdentity == "" || project.AppCreated {
		return ErrUnsafe
	}
	if err := m.verifyProject(ctx, project); err != nil {
		return err
	}
	tip, err := m.targetTip(ctx, project)
	if err != nil {
		return err
	}
	if tip != project.InitialTip {
		return ErrStale
	}
	if err := m.targetClean(ctx, project); err != nil {
		return err
	}
	note := "Agent Chat attach " + project.AttachmentID
	if _, err := m.line(ctx, project.Folder, "show-ref", "--verify", "--quiet", InternalRef); err == nil {
		internal, err := m.resolve(ctx, project.Folder, InternalRef)
		if err != nil {
			return err
		}
		entry, err := m.line(ctx, project.Folder, "reflog", "show", "-1", "--format=%gs", InternalRef)
		if err != nil {
			return err
		}
		if internal != tip || entry != note {
			return fmt.Errorf("%w: private ref was not created by this intake", ErrUnsafe)
		}
		return nil
	} else if !exitCode(err, 1) {
		return err
	}
	_, err = m.line(ctx, project.Folder, "update-ref", "--create-reflog", "-m", note, InternalRef, tip, strings.Repeat("0", len(tip)))
	return err
}

func (m *Manager) readProjectIdentities(project *Project) error {
	var err error
	if project.FolderIdentity, err = directoryIdentity(project.Folder); err != nil {
		return err
	}
	project.CommonIdentity, err = directoryIdentity(project.CommonDir)
	return err
}

func (m *Manager) repoIdentity(ctx context.Context, folder string) (string, error) {
	top, err := m.line(ctx, folder, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top, err = canonicalDir(top)
	if err != nil {
		return "", err
	}
	if top != folder {
		return "", fmt.Errorf("%w: path is not a repository root", ErrUnsafe)
	}
	common, err := m.line(ctx, folder, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return canonicalDir(common)
}

func (m *Manager) verifyProject(ctx context.Context, project Project) error {
	folder, err := canonicalDir(project.Folder)
	if err != nil {
		return err
	}
	if folder != project.Folder || !strings.HasPrefix(project.TargetRef, "refs/heads/") || project.TargetRef == InternalRef {
		return ErrUnsafe
	}
	if _, err := m.line(ctx, folder, "check-ref-format", project.TargetRef); err != nil {
		return ErrUnsafe
	}
	common, err := m.repoIdentity(ctx, folder)
	if err != nil {
		return err
	}
	if common != project.CommonDir {
		return fmt.Errorf("%w: repository identity changed", ErrStale)
	}
	current := Project{Folder: folder, CommonDir: common}
	if err := m.readProjectIdentities(&current); err != nil {
		return err
	}
	if (project.FolderIdentity != "" && current.FolderIdentity != project.FolderIdentity) ||
		(project.CommonIdentity != "" && current.CommonIdentity != project.CommonIdentity) {
		return fmt.Errorf("%w: repository directory identity changed", ErrStale)
	}
	return nil
}

func (m *Manager) InternalTip(ctx context.Context, project Project) (string, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	return m.resolve(ctx, project.Folder, InternalRef)
}

// Advance applies the already-checked integration candidate, conditional on the
// recorded old tip. A caller must persist intent and serialize each repo writer.
func (m *Manager) Advance(ctx context.Context, project Project, expected, next string) error {
	if err := m.verifyProject(ctx, project); err != nil {
		return err
	}
	if !objectID.MatchString(expected) || !objectID.MatchString(next) {
		return ErrUnsafe
	}
	current, err := m.resolve(ctx, project.Folder, InternalRef)
	if err != nil {
		return err
	}
	if current == next {
		return nil
	}
	if current != expected {
		return ErrStale
	}
	if err := m.singleParent(ctx, project.Folder, next, expected); err != nil {
		return err
	}
	if _, err := m.line(ctx, project.Folder, "update-ref", InternalRef, next, expected); err != nil {
		return fmt.Errorf("%w: %w", ErrStale, err)
	}
	return nil
}

// AdvanceRevision exchanges the private integration ref after a journaled
// reconstruction from the current milestone anchor. The user checkout is untouched.
func (m *Manager) AdvanceRevision(ctx context.Context, project Project, anchor, expected string, commits []string) error {
	if err := m.verifyProject(ctx, project); err != nil {
		return err
	}
	if !objectID.MatchString(anchor) || !objectID.MatchString(expected) {
		return ErrUnsafe
	}
	if _, err := m.line(ctx, project.Folder, "merge-base", "--is-ancestor", anchor, expected); err != nil {
		return fmt.Errorf("%w: revision anchor is outside the previous integration chain", ErrStale)
	}
	next := anchor
	for _, commit := range commits {
		if !objectID.MatchString(commit) {
			return ErrUnsafe
		}
		if err := m.singleParent(ctx, project.Folder, commit, next); err != nil {
			return err
		}
		next = commit
	}
	current, err := m.resolve(ctx, project.Folder, InternalRef)
	if err != nil || current == next {
		return err
	}
	if current != expected {
		return ErrStale
	}
	if _, err := m.line(ctx, project.Folder, "update-ref", InternalRef, next, expected); err != nil {
		return fmt.Errorf("%w: %w", ErrStale, err)
	}
	return nil
}

func (m *Manager) singleParent(ctx context.Context, folder, commit, parent string) error {
	out, err := m.line(ctx, folder, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return err
	}
	if out != commit+" "+parent {
		return fmt.Errorf("%w: candidate is not exactly one commit on the expected parent", ErrUnsafe)
	}
	return nil
}

// Reopen verifies the result of Create for a caller with a durable provisioning
// intent for this private app-owned path. It performs no Git mutations.
func (m *Manager) Reopen(ctx context.Context, folder, initialTip string) (Project, error) {
	actual, err := canonicalDir(folder)
	if err != nil {
		return Project{}, err
	}
	if actual != folder {
		return Project{}, ErrUnsafe
	}
	common, err := m.repoIdentity(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	if common != filepath.Join(folder, ".git") {
		return Project{}, ErrUnsafe
	}
	project := Project{
		Folder: folder, CommonDir: common, TargetRef: "refs/heads/main", AppCreated: true,
	}
	if err := m.readProjectIdentities(&project); err != nil {
		return Project{}, err
	}
	target, err := m.targetTip(ctx, project)
	if err != nil {
		return Project{}, err
	}
	internal, err := m.resolve(ctx, folder, InternalRef)
	if err != nil {
		return Project{}, err
	}
	if initialTip == "" {
		initialTip = target
	}
	if target != initialTip || internal != initialTip {
		return Project{}, ErrStale
	}
	parents, err := m.line(ctx, folder, "rev-list", "--parents", "-1", initialTip)
	if err != nil {
		return Project{}, err
	}
	paths, err := m.line(ctx, folder, "ls-tree", "--name-only", initialTip)
	if err != nil {
		return Project{}, err
	}
	subject, err := m.line(ctx, folder, "show", "-s", "--format=%s", initialTip)
	if err != nil {
		return Project{}, err
	}
	if parents != initialTip || paths != "" || subject != "Initialize Agent Chat project" {
		return Project{}, ErrUnsafe
	}
	project.InitialTip = initialTip
	return project, m.targetClean(ctx, project)
}
