package workspace

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// onlineProject attaches a folder whose main branch, and each child's, has a
// local bare repository as its remote.
func onlineProject(t *testing.T, children ...string) (*Manager, Project, map[string]string) {
	t.Helper()
	m, p, _ := submoduleProject(t, children...)
	remotes := map[string]string{}
	for _, path := range append(children, "") {
		folder := filepath.Join(p.Folder, path)
		bare := filepath.Join(filepath.Dir(p.Folder), "bare-"+path+".git")
		gittest.Git(t, folder, "clone", "--bare", "--no-hardlinks", "--template=", folder, bare)
		gittest.Git(t, folder, "remote", "add", "origin", bare)
		gittest.Git(t, folder, "config", "branch.main.remote", "origin")
		gittest.Git(t, folder, "config", "branch.main.merge", "refs/heads/main")
		remotes[path] = bare
	}
	return m, p, remotes
}

// addOnline commits files to main on the remote, as somebody else would.
func addOnline(t *testing.T, bare string, files gittest.Files) string {
	t.Helper()
	clone := t.TempDir()
	gittest.Git(t, clone, "clone", "--quiet", "--template=", bare, ".")
	commit := gittest.Commit(t, clone, files)
	gittest.Git(t, clone, "push", "--quiet", "origin", "HEAD:main")
	return commit
}

func publications(t *testing.T, m *Manager, p Project, tip string) []Publication {
	t.Helper()
	pubs, err := m.Publications(t.Context(), p, tip)
	if err != nil {
		t.Fatal(err)
	}
	return pubs
}

// The work goes online on the app's branch, a submodule's before the project
// that records it, and once it is in main Git shows it there. The operator's
// own branch, checkout and view of main online stay as they are.
func TestFinishedWorkGoesOnlineSubmodulesFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := onlineProject(t, "art", "audio")
	tip := integratePart(t, m, p, gittest.Files{"scene.txt": "scene\n", "art/asset.txt": "new art\n"}, "art")
	pubs := publications(t, m, p, tip)
	if len(pubs) != 2 || pubs[0].Path != "art" || pubs[1].Path != "" || pubs[1].Commit != tip || pubs[0].In || pubs[1].In || len(pubs[1].New) != 1 {
		t.Fatalf("what has to go online: %+v", pubs)
	}
	for _, pub := range pubs {
		for _, moved := range []bool{true, false} {
			if got, err := m.Push(ctx, pub, "app/work"); err != nil || got != moved {
				t.Fatalf("push %q: moved=%t %v", pub.Path, got, err)
			}
		}
		if got := gittest.Git(t, remotes[pub.Path], "rev-parse", "refs/heads/app/work"); got != pub.Commit {
			t.Fatalf("%q is at %s online", pub.Path, got)
		}
		gittest.Git(t, remotes[pub.Path], "update-ref", "refs/heads/main", pub.Commit)
	}
	if pubs := publications(t, m, p, tip); len(pubs) != 1 || !pubs[0].In || pubs[0].Main != tip {
		t.Fatalf("the merged work isn't seen online: %+v", pubs)
	}
	if gittest.Git(t, p.Folder, "for-each-ref", "refs/remotes/origin/main") != "" || gittest.Git(t, p.Folder, "rev-parse", "HEAD") != p.InitialTip {
		t.Fatal("the operator's refs moved")
	}
}

// A branch with commits the app didn't make is never moved.
func TestPushNeverReplacesOthersCommits(t *testing.T) {
	t.Parallel()
	m, p, remotes := onlineProject(t)
	other := addOnline(t, remotes[""], gittest.Files{"other.txt": "other\n"})
	gittest.Git(t, remotes[""], "branch", "app/work", other)
	pub := publications(t, m, p, integratePart(t, m, p, gittest.Files{"scene.txt": "scene\n"}))[0]
	if _, err := m.Push(t.Context(), pub, "app/work"); err == nil || gittest.Git(t, remotes[""], "rev-parse", "app/work") != other {
		t.Fatalf("a branch of somebody else was moved: %v", err)
	}
}

// What others put online joins the work: nothing to do when it has it, their
// commit when it has all of the work, otherwise a merge with both histories.
// A conflict becomes a merge once it is resolved.
func TestJoinBringsBothSidesTogether(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := onlineProject(t, "art")
	join := func(tip, other, want string) string {
		t.Helper()
		got, err := m.Join(ctx, p, tip, other)
		if err != nil || want != "" && got != want {
			t.Fatalf("joined %s, want %s: %v", got, want, err)
		}
		return got
	}
	upstream := func() string {
		t.Helper()
		pub, err := m.Upstream(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return pub.Main
	}
	theirs := addOnline(t, remotes[""], gittest.Files{"other.txt": "other\n"})
	if got := upstream(); got != theirs {
		t.Fatalf("online is %s, want %s", got, theirs)
	}
	join(p.InitialTip, theirs, theirs)
	join(theirs, p.InitialTip, theirs)
	work := integratePart(t, m, p, gittest.Files{"scene.txt": "scene\n", "art/asset.txt": "new art\n"}, "art")
	both := join(work, theirs, "")
	for _, side := range []string{work, theirs} {
		if !m.Contains(ctx, p, both, side) {
			t.Fatalf("the join lost %s", side)
		}
	}
	expectIn(t, p.Folder, both, "other.txt", "other")
	expectIn(t, p.Folder, both, "scene.txt", "scene")
	if got, want := gittest.Git(t, p.Folder, "rev-parse", both+":art"), gittest.Git(t, p.Folder, "rev-parse", work+":art"); got != want {
		t.Fatal("the join lost the submodule's work")
	}
	// GitHub's own merge commit brings nothing new, so the work stays as it is.
	merged := gittest.Git(t, p.Folder, "commit-tree", p.InitialTip+"^{tree}", "-p", p.InitialTip, "-m", "An empty change")
	join(work, merged, work)

	clash := addOnline(t, remotes[""], gittest.Files{"scene.txt": "their scene\n"})
	upstream()
	conflict := (*ConflictError)(nil)
	if _, err := m.Join(ctx, p, work, clash); !errors.As(err, &conflict) || strings.Join(conflict.Paths, " ") != "scene.txt" {
		t.Fatalf("a clash wasn't found: %v", err)
	}
	folder, err := m.PrepareConflict(ctx, p, conflict)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, folder.Worktree.Path, "scene.txt", "scene\n") // the work's own version stays
	if folder, err = m.Resolve(ctx, folder, "Bring both together"); err != nil {
		t.Fatal(err)
	}
	both, err = m.JoinResolved(ctx, p, work, clash, folder.Commit)
	if err != nil || !m.Contains(ctx, p, both, clash) || !m.Contains(ctx, p, both, work) {
		t.Fatalf("the resolved join lost a side: %v", err)
	}
	expectIn(t, p.Folder, both, "scene.txt", "scene")
}

// Work that is online reaches the operator's folder as it is, submodules
// included, and joined with commits they made themselves.
func TestDeliverAsIsKeepsTheCommits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, _ := onlineProject(t, "art")
	tip := integratePart(t, m, p, gittest.Files{"scene.txt": "scene\n", "art/asset.txt": "new art\n"}, "art")
	own := gittest.Commit(t, p.Folder, gittest.Files{"mine.txt": "mine\n"})
	d, err := m.DeliverAsIs(ctx, p, p.InitialTip, tip, tip)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Moved {
		t.Fatalf("state %s: %v", state, err)
	}
	both, err := m.Join(ctx, p, own, tip)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = m.DeliverAsIs(ctx, p, p.InitialTip, tip, both); err != nil {
		t.Fatal(err)
	}
	deliver(t, m, p, d)
	if gittest.Git(t, p.Folder, "rev-parse", "HEAD") != both || !m.Contains(ctx, p, both, tip) {
		t.Fatal("the folder doesn't have the commits that are online")
	}
	expectFile(t, p.Folder, "mine.txt", "mine\n")
	expectFile(t, p.Folder, "art/asset.txt", "new art\n")
	if missing, err := m.Missing(ctx, p, tip, p.TargetRef); err != nil || len(missing) != 0 {
		t.Fatalf("the folder lacks %v: %v", missing, err)
	}
}

// Only github.com remotes carry owner and repo for pull requests.
func TestOnlyGitHubRemotesGetPullRequests(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"git@github.com:octo/app.git", "ssh://git@github.com/octo/app.git", "ssh://git@github.com:22/octo/app", "https://github.com/octo/app.git"} {
		if owner, repo := githubRepository(raw); owner != "octo" || repo != "app" {
			t.Fatalf("%s: %q %q", raw, owner, repo)
		}
	}
	for _, raw := range []string{"../remote.git", "/srv/app.git", "git@example.com:octo/app.git", "file:///srv/app.git"} {
		if owner, repo := githubRepository(raw); owner != "" || repo != "" {
			t.Fatalf("%s: GitHub repository %q %q", raw, owner, repo)
		}
	}
}
