package workspace

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
)

// usesLFS reports a commit whose tree uses Git LFS: a .gitattributes
// anywhere in it names the lfs filter.
func (m *Manager) usesLFS(ctx context.Context, folder, commit string) (bool, error) {
	files, err := m.git(ctx, folder, nil, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return false, err
	}
	attributes := slices.DeleteFunc(splitNUL(files), func(name string) bool { return path.Base(name) != ".gitattributes" })
	if len(attributes) == 0 {
		return false, nil
	}
	_, err = m.git(ctx, folder, nil, append([]string{"grep", "--quiet", "--fixed-strings", "filter=lfs", commit, "--"}, attributes...)...)
	if exitCode(err, 1) {
		return false, nil
	}
	return err == nil, err
}

// checkLFSObjects asks git-lfs whether every large file between from and to
// is present and intact locally, without moving anything, when the project
// uses Git LFS; git-lfs's own error, including a missing git-lfs, is the
// refusal.
func (m *Manager) checkLFSObjects(ctx context.Context, folder, from, to string) error {
	if lfs, err := m.usesLFS(ctx, folder, to); err != nil || !lfs {
		return err
	}
	_, err := m.git(ctx, folder, nil, "lfs", "fsck", "--objects", "--dry-run", from+".."+to)
	var gitErr *gitError
	if !errors.As(err, &gitErr) || gitErr.detail == "" {
		return err
	}
	return &DeliveryRefusedError{Detail: "git lfs: " + strings.ReplaceAll(gitErr.detail, "\n", "; ")}
}
