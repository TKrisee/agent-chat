package workspace

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Finished work goes into the branch the operator's branch follows on the
// remote, its upstream, while the milestone is still being built. The app
// pushes the project's private branch, whose commits then stay as they are,
// and brings in what others put on the upstream. Git is the only record of
// what is there already.

const gitAccessHint = "Check your connection and access through your SSH agent or configured Git credential helper."

var githubName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}$`)

// Publication is one repository's finished work on its way into its upstream:
// the project's, or that of the submodule at Path.
type Publication struct {
	Path, Remote string
	Owner, Repo  string   // on GitHub only
	Upstream     string   // the remote branch it goes into
	Commit       string   // the finished work
	Main         string   // where the upstream is now
	New          []Commit // what the upstream doesn't have of the work
	In           bool     // it has all of it
	folder       string
}

// githubRepository only recognises github.com remotes for the optional
// GitHub features. Any other remote Git accepts is pushed to as is.
func githubRepository(raw string) (owner, repo string) {
	if host, path, ok := strings.Cut(raw, ":"); ok && !strings.ContainsAny(host, "/\\") && !strings.HasPrefix(path, "//") {
		raw = "ssh://" + host + "/" + path // scp-like user@host:path
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", ""
	}
	owner, repo, _ = strings.Cut(strings.Trim(u.Path, "/"), "/")
	repo = strings.TrimSuffix(repo, ".git")
	if !githubName.MatchString(owner) || !githubName.MatchString(repo) {
		return "", ""
	}
	return owner, repo
}

// upstream is the remote branch the checked-out branch follows, as
// `git push` and `git status` read it.
func (m *Manager) upstream(ctx context.Context, p Project) (Publication, error) {
	out, err := m.line(ctx, p.Folder, "for-each-ref", "--format=%(upstream:remotename)%00%(upstream:remoteref)", p.TargetRef)
	remote, ref, _ := strings.Cut(out, "\x00")
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || remote == "" || remote == "." {
		return Publication{}, fmt.Errorf("%w: the checked-out branch has no upstream branch on a remote", ErrPending)
	}
	pub := Publication{Remote: remote, Upstream: name, folder: p.Folder}
	address, err := m.line(ctx, p.Folder, "remote", "get-url", remote)
	pub.Owner, pub.Repo = githubRepository(address)
	return pub, err
}

// HasUpstream reports whether the checked-out branch is on a remote.
func (m *Manager) HasUpstream(ctx context.Context, p Project) bool {
	_, err := m.upstream(ctx, p)
	return err == nil
}

// remote runs a Git command that uses the network. One that hangs, as on a
// connection that has gone dead, ends in an error. A large upload that needs
// longer goes on where it was the next time.
func (m *Manager) remote(ctx context.Context, folder string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	return m.line(ctx, folder, args...)
}

// fetchUpstream reads where the upstream is now, with its commits. The
// operator's own refs stay as they are.
func (m *Manager) fetchUpstream(ctx context.Context, p Project) (Publication, error) {
	pub, err := m.upstream(ctx, p)
	if err != nil {
		return pub, err
	}
	if _, err := m.remote(ctx, p.Folder, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--refmap=", pub.Remote, "refs/heads/"+pub.Upstream); err != nil {
		return pub, fmt.Errorf("%w: cannot read the branch %s on the remote. %s", ErrPending, pub.Upstream, gitAccessHint)
	}
	pub.Main, err = m.resolve(ctx, p.Folder, "FETCH_HEAD")
	return pub, err
}

// seenRef holds where the upstream was when the app last told about it. It
// also lets the app say without the network what is in there.
func (p Project) seenRef() string { return "refs/agentchat/upstream/" + p.AttachmentID }

// Seen is where the upstream was when See was last called, "" before that.
func (m *Manager) Seen(ctx context.Context, p Project) string {
	commit, _ := m.resolve(ctx, p.Folder, p.seenRef())
	return commit
}

func (m *Manager) See(ctx context.Context, p Project, commit string) error {
	_, err := m.line(ctx, p.Folder, "update-ref", "--no-deref", p.seenRef(), commit)
	return err
}

// Upstream is where the project's upstream is now. Commits it records for
// submodules are fetched from each submodule's own upstream when missing.
func (m *Manager) Upstream(ctx context.Context, p Project) (Publication, error) {
	pub, err := m.fetchUpstream(ctx, p)
	if err == nil {
		err = m.fetchLinks(ctx, p, pub.Main)
	}
	return pub, err
}

func (m *Manager) fetchLinks(ctx context.Context, p Project, commit string) error {
	links, err := m.boundLinks(ctx, p, commit)
	if err != nil {
		return err
	}
	for _, s := range p.Submodules {
		if _, err := m.resolve(ctx, s.Repository.Folder, links[s.Path]); err == nil {
			continue
		}
		if _, err := m.fetchUpstream(ctx, s.Repository); err != nil {
			return branchError(s.Path, err)
		}
	}
	return nil
}

// Publications says for the project, and before it for each submodule whose
// recorded commit its upstream doesn't record, how the work at tip compares
// with the upstream now.
func (m *Manager) Publications(ctx context.Context, p Project, tip string) ([]Publication, error) {
	own, err := m.Upstream(ctx, p)
	if err == nil {
		err = m.compare(ctx, p, &own, tip)
	}
	if err != nil || own.In || len(p.Submodules) == 0 {
		return []Publication{own}, err
	}
	links, err := m.boundLinks(ctx, p, tip)
	if err != nil {
		return nil, err
	}
	there, err := m.boundLinks(ctx, p, own.Main)
	if err != nil {
		return nil, err
	}
	var out []Publication
	for _, s := range p.Submodules {
		if links[s.Path] == there[s.Path] {
			continue
		}
		child, err := m.fetchUpstream(ctx, s.Repository)
		if err == nil {
			err = m.compare(ctx, s.Repository, &child, links[s.Path])
		}
		if err != nil {
			return nil, branchError(s.Path, err)
		}
		child.Path = s.Path
		out = append(out, child)
	}
	return append(out, own), nil
}

func (m *Manager) compare(ctx context.Context, p Project, pub *Publication, work string) (err error) {
	pub.Commit, pub.In = work, m.isAncestor(ctx, p.Folder, work, pub.Main)
	if !pub.In {
		pub.New, err = m.Missing(ctx, p, work, pub.Main)
	}
	return err
}

// Push moves the branch on the remote forward to the work, and reports
// whether it wasn't there yet. Git refuses a branch of that name that has
// other commits.
func (m *Manager) Push(ctx context.Context, pub Publication, branch string) (bool, error) {
	out, err := m.remote(ctx, pub.folder, "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", pub.Remote, pub.Commit+":refs/heads/"+branch)
	return !strings.Contains(out, "\n=\t"), branchError(pub.Path, err)
}

// Pushed is the part of the work that is on the branch on the remote already,
// and not in the upstream yet. It is "" when all or nothing is.
func (m *Manager) Pushed(ctx context.Context, pub Publication, branch string) (string, error) {
	out, err := m.remote(ctx, pub.folder, "ls-remote", pub.Remote, "refs/heads/"+branch)
	there, _, _ := strings.Cut(out, "\t")
	if err != nil || there == "" || there == pub.Commit || !m.isAncestor(ctx, pub.folder, there, pub.Commit) || m.isAncestor(ctx, pub.folder, there, pub.Main) {
		return "", branchError(pub.Path, err)
	}
	return there, nil
}

// Join brings what is on other, such as the upstream, into tip: nothing when
// tip has all of its files, other itself when that has all of tip, and
// otherwise a merge of the two. After a conflict, PrepareConflict and Resolve
// make the merged files, and JoinResolved the merge.
func (m *Manager) Join(ctx context.Context, p Project, tip, other string) (string, error) {
	switch {
	case m.isAncestor(ctx, p.Folder, other, tip):
		return tip, nil
	case m.isAncestor(ctx, p.Folder, tip, other):
		return other, nil
	}
	base, err := m.line(ctx, p.Folder, "merge-base", tip, other)
	if err != nil {
		return "", err
	}
	merged, err := m.Combine(ctx, p, tip, base, other, joinSubject)
	if err != nil || merged.Commit == tip {
		return tip, err
	}
	return m.JoinResolved(ctx, p, tip, other, merged.Commit)
}

const joinSubject = "Bring in the newest work of others"

// JoinResolved makes merged, a commit on tip with the files of both, a merge
// of tip and other, in each submodule it changed as well, so that Git knows
// that other is in it.
func (m *Manager) JoinResolved(ctx context.Context, p Project, tip, other, merged string) (string, error) {
	files, err := m.line(ctx, p.Folder, "rev-parse", "--verify", merged+"^{tree}")
	if err != nil {
		return "", err
	}
	if len(p.Submodules) != 0 {
		var links [3]map[string]string
		for i, commit := range []string{tip, other, merged} {
			if links[i], err = m.boundLinks(ctx, p, commit); err != nil {
				return "", err
			}
		}
		joined := map[string]string{}
		for _, s := range p.Submodules {
			ours, theirs, now := links[0][s.Path], links[1][s.Path], links[2][s.Path]
			if now == ours {
				continue
			}
			joined[s.Path] = theirs
			if !m.isAncestor(ctx, s.Repository.Folder, ours, theirs) {
				if joined[s.Path], err = m.mergeCommit(ctx, s.Repository.Folder, now+"^{tree}", ours, theirs); err != nil {
					return "", branchError(s.Path, err)
				}
			}
		}
		if files, err = m.treeWithLinks(ctx, p.Folder, merged, joined); err != nil {
			return "", err
		}
	}
	return m.mergeCommit(ctx, p.Folder, files, tip, other)
}

func (m *Manager) mergeCommit(ctx context.Context, folder, files, one, two string) (string, error) {
	return m.line(ctx, folder, "commit-tree", files, "-p", one, "-p", two, "-m", joinSubject)
}

// Contains reports whether the work on tip has the commit.
func (m *Manager) Contains(ctx context.Context, p Project, tip, commit string) bool {
	return m.isAncestor(ctx, p.Folder, commit, tip)
}

// Commit names one commit and its subject.
type Commit struct{ ID, Subject string }

// Missing lists the commits that lead to from and to none of have, oldest
// first, without merges.
func (m *Manager) Missing(ctx context.Context, p Project, from string, have ...string) ([]Commit, error) {
	out, err := m.git(ctx, p.Folder, nil, append(append([]string{"log", "-z", "--reverse", "--no-merges", "--format=%H %s", from, "--not"}, have...), "--")...)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, entry := range splitNUL(out) {
		id, subject, _ := strings.Cut(entry, " ")
		commits = append(commits, Commit{ID: id, Subject: subject})
	}
	return commits, nil
}

func branchError(path string, err error) error {
	if err == nil || path == "" || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("submodule %q: %w", path, err)
}
