package workspace

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Remove undoes a project in its folder. Every step is a plain Git
// command run as the operator's own Git, the way they would do it by hand.

// DeleteCreatedFolder deletes the folder the app created for p, only while
// Git finds the project's repository with its first commit there. ErrStale
// means it doesn't. The repository goes last, so a delete that stopped
// halfway can run again.
func (m *Manager) DeleteCreatedFolder(ctx context.Context, p Project) error {
	if !p.AppCreated || !filepath.IsAbs(p.Folder) || !objectID.MatchString(p.InitialTip) {
		return ErrUnsafe
	}
	if _, err := os.Lstat(p.Folder); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	common, err := m.repoIdentity(ctx, p.Folder)
	if err == nil {
		_, err = m.resolve(ctx, p.Folder, p.InitialTip)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || common != p.CommonDir {
		return ErrStale
	}
	entries, err := os.ReadDir(p.Folder)
	for _, entry := range entries {
		if entry.Name() != ".git" {
			err = errors.Join(err, os.RemoveAll(filepath.Join(p.Folder, entry.Name())))
		}
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(p.Folder)
}

const savedReason = "Saved by Slop Machine before removing the project"

// RestoreImport saves the imported folder p and its submodules on the local
// branch backup, puts each back on the branch and commit it had at import,
// and deletes the app's integration ref, its submodule pins and its own
// local branches while each still points at the commit the app left there.
// It returns the folders whose backup branch holds something new and the
// branches kept. Run again after it stopped halfway, each step finds in Git
// what is done and goes on.
func (m *Manager) RestoreImport(ctx context.Context, p Project, backup string, branches []MilestoneBranch) (saved, kept []string, err error) {
	if err := m.verifyProject(ctx, p); err != nil {
		return nil, nil, err
	}
	for _, child := range p.Submodules {
		if err := m.verifySubmoduleIdentity(ctx, p, child); err != nil {
			return nil, nil, err
		}
	}
	git := func(r Submodule, args ...string) error {
		if _, err := m.git(ctx, r.Repository.Folder, nil, args...); err != nil {
			return branchError(r.Path, err)
		}
		return nil
	}
	exists := func(r Submodule, ref string) bool { return git(r, "show-ref", "--verify", "--quiet", ref) == nil }
	// Everything is saved before anything goes back, submodules first, so the
	// project's commit records their saved state. A Remove that stopped
	// halfway left the backup branch: Git carries the folder's changes onto
	// it, or refuses. The commit checked out and the branch the folder goes
	// back to are merged in, so the operator's own commits are saved too.
	backupRef := "refs/heads/" + backup
	for _, r := range repos(p) {
		head, err := m.resolve(ctx, r.Repository.Folder, "HEAD")
		if err != nil {
			return nil, nil, branchError(r.Path, err)
		}
		onto := []string{"switch", "--quiet", "-c", backup}
		if exists(r, backupRef) {
			onto = []string{"switch", "--quiet", "--no-overwrite-ignore", backup}
		}
		if err := git(r, onto...); err != nil {
			return nil, nil, err
		}
		if err := git(r, "add", "-A"); err != nil {
			return nil, nil, err
		}
		if git(r, "diff", "--cached", "--quiet") != nil {
			if err := git(r, "commit", "--quiet", "--no-verify", "-m", savedReason); err != nil {
				return nil, nil, err
			}
		}
		merge := []string{"merge", "--quiet", "--no-verify", "--no-edit", "-s", "ours", "-m", savedReason, head}
		if r.Repository.TargetRef != "" {
			merge = append(merge, r.Repository.TargetRef)
		}
		if err := git(r, merge...); err != nil {
			return nil, nil, err
		}
	}
	// Each folder goes back to its branch at the import commit, or to the
	// import commit itself where it was detached, as a submodule usually is.
	// Only the submodules attached at import are touched, with what they
	// have locally. Git refuses to overwrite an ignored file and names it.
	for _, r := range repos(p) {
		back, own := []string{"--detach"}, p.childPinRef()
		if name, ok := strings.CutPrefix(r.Repository.TargetRef, "refs/heads/"); ok {
			back = []string{"-C", name}
		}
		if r.Path == "" {
			own = p.IntegrationRef
		}
		if err := git(r, append(append([]string{"switch", "--quiet", "--no-overwrite-ignore"}, back...), r.Gitlink)...); err != nil {
			return nil, nil, err
		}
		if err := git(r, "update-ref", "--no-deref", "-d", own); err != nil {
			return nil, nil, err
		}
		for _, branch := range branches {
			ref := "refs/heads/" + branch.Name
			if branch.Path == r.Path && git(r, "update-ref", "--no-deref", "-d", ref, branch.Candidate) != nil && exists(r, ref) {
				kept = append(kept, branch.Name)
			}
		}
		// A backup still at the import commit holds nothing.
		if git(r, "update-ref", "-d", backupRef, r.Gitlink) != nil {
			saved = append(saved, r.Repository.Folder)
		}
	}
	return saved, kept, nil
}

// PutBackUncommitted puts the files that weren't committed when RestoreImport
// saved them on backup into the folder again, as they were. found says there
// were any. Where the project's commits changed the same lines, a file stays
// as it was at import and is named in left. It runs once every folder of the
// project is back, because Git refuses to restore a folder again after it.
func (m *Manager) PutBackUncommitted(ctx context.Context, p Project, backup string) (found bool, left []string, err error) {
	for _, r := range repos(p) {
		folder := r.Repository.Folder
		// A Remove that failed and was pressed again saved more than once.
		saved, err := m.git(ctx, folder, nil, "log", "--reverse", "--no-merges", "--format=%H", "--fixed-strings", "--grep="+savedReason, r.Gitlink+"..refs/heads/"+backup, "--")
		if err != nil || len(saved) == 0 {
			continue // nothing was saved here
		}
		found = true
		for _, commit := range strings.Fields(string(saved)) {
			_, picked := m.git(ctx, folder, nil, "-c", "merge.directoryRenames=false", "cherry-pick", "--no-commit", commit)
			if picked == nil {
				continue
			}
			out, err := m.git(ctx, folder, nil, "diff", "--name-only", "-z", "--diff-filter=U")
			paths := splitNUL(out)
			if err != nil || len(paths) == 0 {
				return found, left, branchError(r.Path, picked)
			}
			for _, args := range [][]string{{"add", "--force", "--"}, {"restore", "--source=HEAD", "--staged", "--worktree", "--"}} {
				if _, err := m.git(ctx, folder, nil, append(args, paths...)...); err != nil {
					return found, left, branchError(r.Path, err)
				}
			}
			for _, name := range paths {
				if !slices.ContainsFunc(p.Submodules, func(child Submodule) bool { return r.Path == "" && child.Path == name }) {
					left = append(left, path.Join(r.Path, name))
				}
			}
		}
		if _, err := m.git(ctx, folder, nil, "reset", "--quiet"); err != nil {
			return found, left, branchError(r.Path, err)
		}
	}
	slices.Sort(left)
	return found, slices.Compact(left), nil
}
