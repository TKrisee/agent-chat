package workspace

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const gitAccessHint = "Check your connection and access through your SSH agent or configured Git credential helper."

var (
	githubName    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}$`)
	errRemoteRead = fmt.Errorf("%w: cannot read the upstream branch. %s", ErrPending, gitAccessHint)
)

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
func (m *Manager) upstream(ctx context.Context, p Project) (MilestoneBranch, error) {
	out, err := m.line(ctx, p.Folder, "for-each-ref", "--format=%(upstream:remotename)%00%(upstream:remoteref)", p.TargetRef)
	remote, ref, _ := strings.Cut(out, "\x00")
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || remote == "" || remote == "." {
		return MilestoneBranch{}, fmt.Errorf("%w: the checked-out branch has no upstream branch on a remote", ErrPending)
	}
	b := MilestoneBranch{Remote: remote, Upstream: name, Base: name}
	address, err := m.line(ctx, p.Folder, "remote", "get-url", remote)
	b.Owner, b.Repo = githubRepository(address)
	return b, err
}

// HasUpstream reports whether the checked-out branch is on a remote.
func (m *Manager) HasUpstream(ctx context.Context, p Project) bool {
	_, err := m.upstream(ctx, p)
	return err == nil
}

// fetchBranch fetches a branch from the remote and returns its tip. The
// operator's own refs stay as they are.
func (m *Manager) fetchBranch(ctx context.Context, p Project, remote, name string) (string, error) {
	if _, err := m.line(ctx, p.Folder, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--refmap=", remote, "refs/heads/"+name); err != nil {
		return "", errRemoteRead
	}
	return m.resolve(ctx, p.Folder, "FETCH_HEAD")
}

// PushMilestone pushes the milestone's branches, submodules first, since the
// project records their commits. A new branch is pushed only while its name
// is free on the remote, and a follow-up only moves its branch forward, so
// Git never overwrites a commit the app didn't make.
func (m *Manager) PushMilestone(ctx context.Context, p Project, d *Delivery) error {
	for i, b := range d.Branches {
		if b.Pushed {
			continue
		}
		repo, err := milestoneRepository(p, b)
		if err != nil {
			return err
		}
		ref := "refs/heads/" + b.Name
		push := []string{"push", "--no-follow-tags", "--recurse-submodules=no", b.Remote, b.Candidate + ":" + ref}
		if b.Previous == "" {
			push = append(push, "--force-with-lease="+ref+":")
		}
		if _, err := m.line(ctx, repo.Folder, push...); err != nil {
			return branchError(b.Path, fmt.Errorf("%w: Git could not push the milestone branch %s. The remote may have a branch of that name or rules against it. %s", ErrPending, b.Name, gitAccessHint))
		}
		d.Branches[i].Pushed = true
	}
	return nil
}

func branchError(path string, err error) error {
	if err == nil || path == "" || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("submodule %q: %w", path, err)
}
