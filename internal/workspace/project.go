package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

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
	if _, err := m.line(ctx, folder, "commit", "--no-verify", "--allow-empty", "-m", "Initialize Slop Machine project"); err != nil {
		return Project{}, err
	}
	project, err := m.Attach(ctx, folder, "work")
	project.AppCreated = true
	return project, err
}

// Attach takes a folder into the app: its checked-out branch, that branch's
// tip, and the project's own integration branch there, slop-machine/<id>, which
// starts at the tip. id is one the app made for this project and folder, so
// attaching again after a crash finds its own branch and never an earlier
// project's.
func (m *Manager) Attach(ctx context.Context, folder, id string) (Project, error) {
	project, err := m.inspectTarget(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	project.AttachmentID = id
	project.IntegrationRef = "refs/heads/slop-machine/" + id[:min(len(id), 12)]
	_, err = m.line(ctx, project.Folder, "update-ref", "--no-deref", project.IntegrationRef, project.InitialTip)
	return project, err
}

// inspectTarget reads the repository root, its checked-out branch and that
// branch's tip, and the submodules the tip records.
func (m *Manager) inspectTarget(ctx context.Context, folder string) (Project, error) {
	project, err := m.InspectExisting(ctx, folder)
	if err != nil {
		return Project{}, err
	}
	project.TargetRef, err = m.line(ctx, project.Folder, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return Project{}, fmt.Errorf("%w: choose a local branch to attach", ErrPending)
	}
	if project.InitialTip, err = m.TargetTip(ctx, project); err != nil {
		return Project{}, err
	}
	project.Submodules, err = m.inspectSubmodules(ctx, project, project.InitialTip)
	return project, err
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
	return Project{Folder: actual, CommonDir: common}, nil
}

// InspectContaining resolves a real directory to its containing checkout.
func (m *Manager) InspectContaining(ctx context.Context, folder string) (Project, error) {
	if !filepath.IsAbs(folder) {
		return Project{}, ErrUnsafe
	}
	actual, err := canonicalDir(folder)
	if err != nil {
		return Project{}, err
	}
	top, err := m.line(ctx, actual, "rev-parse", "--show-toplevel")
	if err != nil {
		return Project{}, err
	}
	return m.InspectExisting(ctx, top)
}

func (m *Manager) integrationTip(ctx context.Context, p Project) (string, error) {
	return m.resolve(ctx, p.Folder, p.IntegrationRef)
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

// verifyProject asks Git whether the folder is still the attached repository.
func (m *Manager) verifyProject(ctx context.Context, project Project) error {
	common, err := m.repoIdentity(ctx, project.Folder)
	if err != nil {
		return err
	}
	if common != project.CommonDir {
		return fmt.Errorf("%w: repository identity changed", ErrStale)
	}
	return nil
}

func (m *Manager) InternalTip(ctx context.Context, project Project) (string, error) {
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	return m.integrationTip(ctx, project)
}

// Depth is how many commits lead to one, itself included.
func (m *Manager) Depth(ctx context.Context, project Project, commit string) (int, error) {
	count, err := m.line(ctx, project.Folder, "rev-list", "--count", "--first-parent", commit)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(count)
}

// Advance moves the private integration ref from expected to next. Git's
// compare-and-swap refuses a ref that moved meanwhile.
func (m *Manager) Advance(ctx context.Context, project Project, expected, next string) error {
	current, err := m.integrationTip(ctx, project)
	if err != nil {
		return err
	}
	if current != next {
		if _, err := m.line(ctx, project.Folder, "update-ref", "--no-deref", project.IntegrationRef, next, expected); err != nil {
			return fmt.Errorf("%w: %w", ErrStale, err)
		}
	}
	return m.syncChildPins(ctx, project, expected, next)
}
