package workspace

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// OperatorChange is one uncommitted change in the operator's folder, named
// by its path there. The Lead judges it; the app never acts on one it didn't
// list.
type OperatorChange struct {
	Path     string `json:"path"`
	State    string `json:"state"` // modified, added, deleted, untracked, unmerged or pointer
	Diff     string `json:"diff,omitempty"`
	Withheld string `json:"withheld,omitempty"`
}

const (
	operatorDiffLimit  = 8 << 10
	operatorDiffBudget = 256 << 10
	operatorChangeCap  = 500
)

// OperatorChanges lists the uncommitted changes in the operator's folder and
// its attached submodules, or only those at the paths in only. Ignored files
// are left out. It only reads. The second result counts changes past the
// listing cap.
func (m *Manager) OperatorChanges(ctx context.Context, p Project, only ...string) ([]OperatorChange, int, error) {
	var changes []OperatorChange
	budget, omitted, wanted := operatorDiffBudget, 0, byRepository(p, only)
	for _, repo := range repos(p) {
		if len(only) != 0 && len(wanted[repo.Path]) == 0 {
			continue
		}
		records, err := m.status(ctx, p, repo, wanted[repo.Path])
		if err != nil {
			return nil, 0, err
		}
		for _, record := range records {
			if len(changes) == operatorChangeCap {
				omitted++
				continue
			}
			name := record[3:]
			change := OperatorChange{Path: path.Join(repo.Path, name), State: changeState(p, repo, record)}
			switch {
			case operatorCredentialPath(name):
				change.Withheld = "credential file, contents not shown"
			case budget <= 0:
				change.Withheld = "not shown: too many changes to show them all"
			default:
				change.Diff = m.operatorDiff(ctx, repo.Repository.Folder, name, change.State)
				budget -= len(change.Diff)
			}
			changes = append(changes, change)
		}
	}
	return changes, omitted, nil
}

// byRepository sorts paths in the project by the submodule that holds them,
// "" for the project itself, each relative to its repository.
func byRepository(p Project, paths []string) map[string][]string {
	files := map[string][]string{}
	for _, name := range paths {
		in := ""
		for _, sub := range p.Submodules {
			if rest, ok := strings.CutPrefix(name, sub.Path+"/"); ok {
				in, name = sub.Path, rest
			}
		}
		files[in] = append(files[in], name)
	}
	return files
}

// status is `git status` in one repository, for all its files or only some:
// two letters, a space and the path for each change.
func (m *Manager) status(ctx context.Context, p Project, repo Submodule, only []string) ([]string, error) {
	if repo.Path != "" {
		if err := m.verifySubmoduleIdentity(ctx, p, repo); err != nil {
			return nil, err
		}
	}
	out, err := m.git(ctx, repo.Repository.Folder, nil, append([]string{"status", "--porcelain", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=dirty", "--"}, only...)...)
	return splitNUL(out), err
}

func changeState(p Project, repo Submodule, record string) string {
	letters, name := record[:2], record[3:]
	switch {
	case repo.Path == "" && slices.ContainsFunc(p.Submodules, func(sub Submodule) bool { return sub.Path == name }):
		return "pointer"
	case letters == "??":
		return "untracked"
	case strings.Contains(letters, "U"), letters == "AA", letters == "DD":
		return "unmerged"
	case strings.Contains(letters, "D"):
		return "deleted"
	case strings.Contains(letters, "A"):
		return "added"
	}
	return "modified"
}

// operatorDiff is the start of a change's diff. Git shows a link as its
// text, and says when a file is binary.
func (m *Manager) operatorDiff(ctx context.Context, folder, name, state string) string {
	what := []string{"HEAD", "--", name}
	if state == "untracked" {
		what = []string{"--no-index", "--", "/dev/null", name}
	}
	out, err := execGit(ctx, folder, gitRun{limit: operatorDiffLimit}, append([]string{"diff", "--no-ext-diff", "--no-color"}, what...)...)
	if err != nil && !exitCode(err, 1) { // 1 says that --no-index found a difference
		return "Git can't show this change."
	}
	return string(out)
}

// FileContents is a digest of what the files hold now, a link as its text
// and a submodule as its commit. It tells whether one changed since the
// operator was asked about it.
func (m *Manager) FileContents(ctx context.Context, p Project, paths []string) (string, error) {
	digest := sha256.New()
	for _, name := range paths {
		file := filepath.Join(p.Folder, name)
		info, err := os.Lstat(file)
		fmt.Fprintf(digest, "\x00%s\x00%t\x00", name, err == nil)
		switch {
		case os.IsNotExist(err):
		case err != nil:
			return "", err
		case info.Mode()&os.ModeSymlink != 0:
			link, _ := os.Readlink(file)
			io.WriteString(digest, link)
		case info.IsDir():
			head, _ := m.resolve(ctx, file, "HEAD")
			io.WriteString(digest, head)
		case info.Mode().IsRegular():
			data, err := os.Open(file)
			if err == nil {
				_, err = io.Copy(digest, data)
				data.Close()
			}
			if err != nil {
				return "", err
			}
		}
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

// Stash is an entry the app made in a repository's stash list.
type Stash struct{ Folder, Commit string }

// SaveOperatorChanges runs the operator's choice for the uncommitted changes
// at these paths in their own folder: commit, stash or reset. It runs Git
// the way the operator would by hand, with their identity, configuration and
// hooks. It returns the entries it leaves in the stash, also on an error.
func (m *Manager) SaveOperatorChanges(ctx context.Context, p Project, action string, paths []string, message string) ([]Stash, error) {
	files := byRepository(p, paths)
	var stashes []Stash
	for _, repo := range repos(p) { // submodules first
		if len(files[repo.Path]) == 0 {
			continue
		}
		records, err := m.status(ctx, p, repo, files[repo.Path])
		if err != nil {
			return stashes, err
		}
		if len(records) == 0 {
			continue // changed back, or committed by hand
		}
		own, dir := make([]string, len(records)), repo.Repository.Folder
		for i, record := range records {
			own[i] = record[3:]
		}
		if action == "commit" {
			if _, err = m.git(ctx, dir, nil, append([]string{"add", "-A", "--"}, own...)...); err == nil {
				_, err = m.git(ctx, dir, []byte(message), append([]string{"commit", "--quiet", "-F", "-", "--only", "--"}, own...)...)
			}
			if err != nil {
				return stashes, err
			}
			if repo.Path != "" {
				files[""] = append(files[""], repo.Path) // its new pointer
			}
			continue
		}
		before, _ := m.resolve(ctx, dir, "refs/stash")
		if _, err := m.git(ctx, dir, nil, append([]string{"stash", "push", "--quiet", "--include-untracked", "-m", message, "--"}, own...)...); err != nil {
			return stashes, err
		}
		if made, _ := m.resolve(ctx, dir, "refs/stash"); made != before {
			stashes = append(stashes, Stash{Folder: dir, Commit: made})
		}
	}
	if action != "reset" {
		return stashes, nil
	}
	for _, stash := range stashes {
		if _, err := m.unstash(ctx, stash, "drop"); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// unstash pops or drops the entry, wherever it sits in the stash list. It
// reports false when the entry is gone.
func (m *Manager) unstash(ctx context.Context, stash Stash, how string) (bool, error) {
	list, err := m.line(ctx, stash.Folder, "stash", "list", "--format=%H")
	if err != nil {
		return false, err
	}
	i := slices.Index(strings.Split(list, "\n"), stash.Commit)
	if i < 0 {
		return false, nil
	}
	_, err = m.git(ctx, stash.Folder, nil, "stash", how, "--quiet", fmt.Sprintf("stash@{%d}", i))
	return true, err
}

// BringBack pops the entry, as `git stash pop` by hand. When Git can't apply
// it cleanly, it keeps the entry, conflicted files keep the delivered
// version, and clash is true.
func (m *Manager) BringBack(ctx context.Context, stash Stash) (clash bool, err error) {
	found, err := m.unstash(ctx, stash, "pop")
	if err == nil || !found {
		return false, err
	}
	conflicted, err := m.git(ctx, stash.Folder, nil, "diff", "--name-only", "-z", "--diff-filter=U")
	if paths := splitNUL(conflicted); err == nil && len(paths) != 0 {
		_, err = m.git(ctx, stash.Folder, nil, append([]string{"checkout", "HEAD", "--"}, paths...)...)
	}
	return true, err
}

// CarryOperatorCommits puts the operator's commits that carry trailer, of
// those on their checked-out branch that base doesn't have (base..HEAD),
// onto base, oldest first. The result is where the agents start. Only those
// commits travel; the operator's other commits stay where they are. One that
// already builds on base travels as it is.
func (m *Manager) CarryOperatorCommits(ctx context.Context, p Project, base, trailer string) (string, error) {
	key, value, _ := strings.Cut(trailer, ": ")
	out, err := m.git(ctx, p.Folder, nil, "log", "-z", "--reverse", "--format=%H %P%n%(trailers:key="+key+",valueonly)%n%B", base+"..HEAD", "--")
	if err != nil {
		return "", err
	}
	for _, entry := range splitNUL(out) {
		commits, rest, _ := strings.Cut(entry, "\n")
		carries, message, _ := strings.Cut(rest, "\n")
		if carries != value {
			continue
		}
		commit, parent, _ := strings.Cut(commits, " ")
		if parent == base {
			base = commit
			continue
		}
		base, _, err = m.put(ctx, p, base, parent, commit, nil, func(folder, files, parent string) (string, error) {
			return m.commitTree(ctx, folder, files, parent, strings.TrimSpace(message))
		})
		if err != nil {
			return "", err
		}
	}
	return base, nil
}
