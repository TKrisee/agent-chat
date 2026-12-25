package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// milestoneFixture attaches a folder whose main branch, and each child's, has
// a local bare repository as its remote.
func milestoneFixture(t *testing.T, children ...string) (*Manager, Project, map[string]string) {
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

func prepareMilestone(t *testing.T, m *Manager, p Project, previous []MilestoneBranch, name string, children ...string) Delivery {
	t.Helper()
	ctx := t.Context()
	onto, err := m.MilestoneBase(ctx, p, previous)
	if err != nil {
		t.Fatal(err)
	}
	base := onto.Branch
	current, err := m.InternalTip(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Advance(ctx, p, current, base.Parent); err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, p, base.Parent, children...)
	files := []string{"milestone.txt"}
	for _, child := range children {
		files = append(files, child+"/asset.txt")
	}
	content := name
	for _, b := range previous {
		if b.Merge != "" {
			content += "-updated"
			break
		}
	}
	for _, file := range files {
		gittest.Write(t, tree.Path, file, content)
	}
	change := integrate(t, m, p, capture(t, m, tree, files...))
	d, err := m.PrepareDelivery(ctx, p, base.Parent, change.Commit, "Milestone", &onto)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.NameDelivery(ctx, p, &d, name); err != nil {
		t.Fatal(err)
	}
	deliver(t, m, p, d)
	return d
}

func TestMilestoneBranchesStackAndPublishChildrenFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t, "art")
	before, err := os.ReadFile(filepath.Join(p.CommonDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	first := prepareMilestone(t, m, p, nil, "lead/first", "art")
	if len(first.Branches) != 2 || first.Branches[0].Path != "art" {
		t.Fatal("child branch missing")
	}
	if state, err := m.DeliveryState(ctx, p, first); err != nil || state != Delivered {
		t.Fatalf("delivered milestone branches: %q %v", state, err)
	}
	away := remotes["art"] + ".away"
	if err := os.Rename(remotes["art"], away); err != nil {
		t.Fatal(err)
	}
	if err := m.PushMilestone(ctx, p, &first); err == nil || first.Branches[1].Pushed || gittest.Git(t, remotes[""], "for-each-ref", "refs/heads/lead") != "" {
		t.Fatalf("the project was pushed without its submodule's commit: %v", err)
	}
	if err := os.Rename(away, remotes["art"]); err != nil {
		t.Fatal(err)
	}
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	second := prepareMilestone(t, m, p, first.Branches, "lead/second", "art")
	for i, b := range second.Branches {
		if b.Parent != first.Branches[i].Candidate || b.Base != "lead/first" {
			t.Fatalf("wrong stacked base: %+v", b)
		}
	}
	if err := m.PushMilestone(ctx, p, &second); err != nil {
		t.Fatal(err)
	}
	for _, b := range second.Branches {
		dir := filepath.Join(p.Folder, b.Path)
		if gittest.Git(t, remotes[b.Path], "rev-parse", "refs/heads/"+b.Name) != b.Candidate || gittest.Git(t, dir, "rev-parse", "HEAD") != gittest.Git(t, remotes[b.Path], "rev-parse", "main") {
			t.Fatal("wrong branch changed")
		}
		if gittest.Git(t, dir, "status", "--porcelain") != "" || gittest.Git(t, dir, "symbolic-ref", "HEAD") != "refs/heads/main" {
			t.Fatal("operator checkout changed")
		}
	}
	after, err := os.ReadFile(filepath.Join(p.CommonDir, "config"))
	if err != nil || string(before) != string(after) {
		t.Fatal("upstream config changed")
	}
}

// A remote branch of the same name that the app didn't make is never moved.
func TestMilestoneRejectsExistingRemoteBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t)
	d := prepareMilestone(t, m, p, nil, "lead/only")
	gittest.Git(t, remotes[""], "update-ref", "refs/heads/lead/only", p.InitialTip)
	if err := m.PushMilestone(ctx, p, &d); err == nil {
		t.Fatal("existing remote branch accepted")
	}
	if gittest.Git(t, remotes[""], "rev-parse", "refs/heads/lead/only") != p.InitialTip {
		t.Fatal("existing remote branch was replaced")
	}
	// Once the operator's Git knows that branch, the Lead has to pick another name.
	gittest.Git(t, p.Folder, "fetch", "--quiet", "origin")
	next := Delivery{Branches: []MilestoneBranch{{Remote: "origin", Base: "main", Upstream: "main", Candidate: d.Candidate}}}
	if err := m.NameDelivery(ctx, p, &next, "lead/only"); !errors.Is(err, ErrPending) {
		t.Fatalf("the name of a remote branch was accepted: %v", err)
	}
}

func TestMilestoneUnstackAndProtectLocalCommits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t)
	personal := gittest.Commit(t, p.Folder, gittest.Files{"personal.txt": "private\n"})
	first := prepareMilestone(t, m, p, nil, "lead/one")
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, remotes[""], "ls-tree", "-r", "--name-only", first.Candidate); strings.Contains(got, "personal.txt") {
		t.Fatal("personal work reached milestone branch")
	}
	if gittest.Git(t, p.Folder, "rev-parse", "HEAD") != personal {
		t.Fatal("operator commit moved")
	}
	// Simulate the hosting service merging the first PR. No operator fetch
	// or checkout is needed before starting the next milestone on main.
	gittest.Git(t, remotes[""], "update-ref", "refs/heads/main", first.Candidate, p.InitialTip)
	second := prepareMilestone(t, m, p, first.Branches, "lead/two")
	if b := second.Branches[0]; b.Base != "main" || b.Parent != first.Candidate {
		t.Fatalf("still stacked: %+v", b)
	}
	if gittest.Git(t, p.Folder, "rev-parse", "HEAD") != personal || gittest.Git(t, p.Folder, "rev-parse", "lead/two") != second.Candidate {
		t.Fatal("the milestone branch moved the operator's branch")
	}
}

func TestMilestoneLocalOnlyStack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t)
	gittest.Write(t, p.Folder, "milestone.txt", "operator draft\n")
	first := prepareMilestone(t, m, p, nil, "lead/local")
	next := prepareMilestone(t, m, p, first.Branches, "lead/next")
	if next.Parent != first.Candidate || next.Branches[0].Base != "lead/local" {
		t.Fatal("wrong local stack base")
	}
	if gittest.Git(t, remotes[""], "for-each-ref", "refs/heads/lead") != "" {
		t.Fatal("a milestone branch was pushed before its push")
	}
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	if err := m.PushMilestone(ctx, p, &next); err != nil {
		t.Fatal(err)
	}
	expectFile(t, p.Folder, "milestone.txt", "operator draft\n")
	if got := gittest.Git(t, remotes[""], "show", "lead/next:milestone.txt"); got != "lead/next" {
		t.Fatal("operator draft included in a milestone")
	}
}

// Any remote Git accepts works, here a path relative to the repository.
// Only github.com remotes carry owner/repo for the optional GitHub features.
func TestMilestonePushesToRelativeRemote(t *testing.T) {
	t.Parallel()
	m, p, remotes := milestoneFixture(t)
	bare := filepath.Join(filepath.Dir(p.Folder), "remote.git")
	gittest.Git(t, p.Folder, "clone", "--bare", "--no-hardlinks", "--template=", remotes[""], bare)
	gittest.Git(t, p.Folder, "remote", "set-url", "origin", "../remote.git")
	d := prepareMilestone(t, m, p, nil, "lead/relative")
	if err := m.PushMilestone(t.Context(), p, &d); err != nil {
		t.Fatal(err)
	}
	b := d.Branches[0]
	if !b.Pushed || b.Owner != "" || b.Repo != "" || gittest.Git(t, bare, "rev-parse", "refs/heads/lead/relative") != b.Candidate {
		t.Fatalf("relative remote not pushed: %+v", b)
	}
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

// Git's own branch-name rules decide the Lead's milestone branch name, and a
// branch that exists, the app's own integration branch included, is refused.
func TestNameDeliveryUsesGitsBranchNameRules(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	gittest.Git(t, p.Folder, "switch", "--quiet", "-c", "previous")
	gittest.Git(t, p.Folder, "switch", "--quiet", "main")
	unnamed := func() Delivery {
		return Delivery{Branches: []MilestoneBranch{{Remote: "origin", Base: "main", Upstream: "main", Candidate: p.InitialTip}}}
	}
	d := unnamed()
	if err := m.NameDelivery(t.Context(), p, &d, "fix/ünïcode-menu"); err != nil || d.Branches[0].Name != "fix/ünïcode-menu" {
		t.Fatalf("Git accepts the name, the app refused it: %v", err)
	}
	for _, name := range []string{"@{-1}", strings.TrimPrefix(p.IntegrationRef, "refs/heads/")} {
		d := unnamed()
		if err := m.NameDelivery(t.Context(), p, &d, name); !errors.Is(err, ErrPending) {
			t.Fatalf("NameDelivery(%q) = %v, want a refusal", name, err)
		}
	}
}
