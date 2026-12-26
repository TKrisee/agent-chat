package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// native writes paths the way this system does, and onDrive also puts the
// absolute ones on a drive where there are drives.
func native(paths []string) []string {
	var out []string
	for _, path := range paths {
		out = append(out, filepath.FromSlash(path))
	}
	return out
}

func onDrive(paths []string) []string {
	out := native(paths)
	for i, path := range paths {
		if path[0] == '/' {
			out[i] = filepath.VolumeName(os.TempDir()) + out[i]
		}
	}
	return out
}

func TestCompositeLayoutMirrorsMembers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		folders []string
		want    []string
	}{
		{[]string{"/Users/k/Herd/shop", "/Users/k/Herd/billing"}, []string{"shop", "billing"}},
		{[]string{"/Users/k/Herd/shop", "/Users/k/pkgs/core"}, []string{"Herd/shop", "pkgs/core"}},
		{[]string{"/a/x", "/b/y"}, []string{"a/x", "b/y"}},
		{[]string{"/Users/k/Herd/shop"}, []string{"shop"}},
		{[]string{"/Users/k/Herd/..shop", "/Users/k/Herd/billing"}, []string{"..shop", "billing"}},
	} {
		got, err := CompositeLayout(onDrive(tc.folders))
		if err != nil || !slices.Equal(got, native(tc.want)) {
			t.Errorf("CompositeLayout(%v) = %v, %v; want %v", tc.folders, got, err, tc.want)
		}
	}
	if runtime.GOOS == "windows" {
		if got, err := CompositeLayout([]string{`C:\a\x`, `D:\b\y`}); err != nil || !slices.Equal(got, []string{`a\x`, `D\b\y`}) {
			t.Errorf("folders on two drives: %v, %v", got, err)
		}
	}
	for _, bad := range [][]string{{"/a/x", "/a/x/y"}, {"/a/x", "/a/x"}, {"relative", "/a"}, {}} {
		if _, err := CompositeLayout(onDrive(bad)); err == nil {
			t.Errorf("CompositeLayout(%v) accepted overlapping or invalid folders", bad)
		}
	}
}

// The folders of a project are side by side, as the operator has them, so a
// path from one to another leads to the worker's copy.
func TestAWorkersFoldersKeepRelativePaths(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	var checkouts []Checkout
	for _, name := range []string{"shop", "billing"} {
		folder := filepath.Join(root, "herd", name)
		gittest.Repo(t, folder, gittest.Files{"name.txt": name})
		p := attach(t, m, folder)
		checkouts = append(checkouts, Checkout{Project: p, Commit: p.InitialTip})
	}
	tree, err := m.PrepareWork(t.Context(), checkouts)
	if err != nil {
		t.Fatal(err)
	}
	expectFile(t, tree.Path, "name.txt", "shop")
	expectFile(t, tree.Path, "../billing/name.txt", "billing")
	if len(tree.Siblings) != 1 || tree.Siblings[0].Path != filepath.Join(tree.Path, "../billing") {
		t.Fatalf("siblings: %+v", tree.Siblings)
	}
	for _, checkout := range checkouts {
		clean(t, m, checkout.Project) // the first takes the whole set
		expectNoCopies(t, m, checkout.Project)
	}
}

// A copy's path is longer than the operator's own folder. Windows ends a path at
// 260 characters for programs that don't ask for more, as Git does by default.
func TestACopyHoldsFilesWithLongPaths(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	folder := filepath.Join(root, "project")
	name := strings.Repeat("long/", (240-len(folder))/5) + "file.txt"
	gittest.Repo(t, folder, gittest.Files{name: "here\n"})
	tree := prepare(t, m, attach(t, m, folder), "")
	expectFile(t, tree.Path, name, "here\n")
	gittest.Write(t, tree.Path, name, "changed\n")
	capture(t, m, tree, name)
}

// operatorFixture is a folder the way an operator has it: on feature, with
// main not checked out, a tag, a stash, an uncommitted draft and their own
// identity only in the repository's config.
func operatorFixture(t *testing.T) (*Manager, Project) {
	t.Helper()
	m, root := testManager(t)
	folder := filepath.Join(root, "project")
	gittest.Repo(t, folder, gittest.Files{"readme.txt": "main\n"})
	gittest.Git(t, folder, "tag", "v1")
	gittest.Git(t, folder, "switch", "--quiet", "-c", "feature")
	gittest.Commit(t, folder, gittest.Files{"feature.txt": "feature\n"})
	gittest.Write(t, folder, "readme.txt", "stashed\n")
	gittest.Git(t, folder, "stash", "push", "--quiet", "-m", "operator stash")
	gittest.Write(t, folder, "draft.txt", "operator draft\n")
	gittest.Git(t, folder, "config", "user.name", "Operator Local")
	gittest.Git(t, folder, "config", "user.email", "operator@example.invalid")
	return m, attach(t, m, folder)
}

// runInCopy runs a worker's command in its folder.
func runInCopy(copy, command string) error {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = copy
	return cmd.Run()
}

// A worker's folder leaves the operator's branches, HEAD, stash and changes as
// they are, also when a command changed what .git in the folder says. A
// normal delivery lands on the operator's branch, with their identity.
func TestAWorkersFolderLeavesYourRepositoryAsItIs(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	m, p := operatorFixture(t)
	state := func() string {
		var out []string
		for _, args := range [][]string{
			{"for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags", "refs/stash"},
			{"symbolic-ref", "HEAD"}, {"config", "--local", "--list"},
			{"status", "--porcelain=v1", "--untracked-files=all"},
		} {
			out = append(out, gittest.Git(t, p.Folder, args...))
		}
		return strings.Join(out, "\n")
	}
	before := state()
	worker := prepare(t, m, p, "")
	// A command may put a link to the operator's repository in place of .git.
	if err := runInCopy(worker.Path, `rm .git && ln -s '`+p.Folder+`/.git' .git`); err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, worker.Path, "part.txt", "checked\n")
	commit := capture(t, m, worker, "part.txt")
	if after := state(); after != before {
		t.Fatalf("the worker's folder changed your repository:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	gittest.Git(t, p.Folder, "switch", "--quiet", "main") // no branch is in use elsewhere
	gittest.Git(t, p.Folder, "switch", "--quiet", "feature")
	part := integrate(t, m, p, commit)
	deliver(t, m, p, prepareDelivery(t, m, p, p.InitialTip, part.Commit))
	expectFile(t, p.Folder, "part.txt", "checked\n")
	expectFile(t, p.Folder, "draft.txt", "operator draft\n")
	if got := gittest.Git(t, p.Folder, "log", "-1", "--format=%an", "refs/heads/feature"); got != "Operator Local" {
		t.Fatalf("the delivered commit's author is %q, not your repository's identity", got)
	}
	clean(t, m, p)
	expectNoCopies(t, m, p)
}

// A command can put a link to the operator's folder in the place of the one
// a submodule or a warm folder is in. The app doesn't follow it, and what it
// had committed in the submodule is still saved.
func TestALinkInACopyLeadsTheAppNowhere(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "libs/art")
	outside := filepath.Join(p.Folder, "libs")
	tree := prepare(t, m, p, "", "libs/art")
	art := tree.Submodules[0].Tree
	gittest.Write(t, art.Path, "new.txt", "asset\n")
	capture(t, m, tree, "libs/art/new.txt")
	commit := gittest.Git(t, art.Path, "rev-parse", "HEAD")
	libs := filepath.Join(tree.Path, "libs")
	if err := os.RemoveAll(libs); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, libs); err != nil {
		t.Skip("this account can't make links")
	}
	if _, err := m.gitIn(t.Context(), art, nil, "status"); err == nil {
		t.Error("the app's Git ran in the folder the link leads to")
	}
	warm := tree
	warm.Project.Folder = t.TempDir()
	gittest.Write(t, warm.Project.Folder, "libs/cache/x", "x")
	if err := m.PrepareWarmInputs(t.Context(), warm, nil, "libs/cache"); err == nil {
		t.Error("a warm folder was copied through the link")
	}
	clean(t, m, p)
	expectFile(t, outside, "art/asset.txt", "original\n")
	if _, err := os.Lstat(filepath.Join(outside, "cache")); !os.IsNotExist(err) {
		t.Errorf("a warm folder reached the folder the link leads to: %v", err)
	}
	if refs := gittest.Git(t, filepath.Join(outside, "art"), "for-each-ref", "--contains", commit, "--format=%(refname)", "refs/agentchat/archives/"); refs == "" {
		t.Error("the submodule's captured work was not saved")
	}
	expectNoCopies(t, m, p)
}

// Only the app runs Git. The agents' CLIs still look at it in the copy,
// outside the fence, and the app saves the copy when it goes. Neither runs a
// program that a repository a command made there names, and build tools see the
// copy's real commit.
func TestARepositoryACommandMadeInACopyCountsForNothing(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	m, p, _ := submoduleProject(t, "art", "unused")
	temp := t.TempDir()
	plant := `rm -rf .git && git init -q . && git config user.name x && git config user.email x@x && echo 1 > f && git add f && git commit -q -m x &&
		git config filter.x.clean 'touch "` + temp + `/ran"; cat' && echo '* filter=x' > .git/info/attributes && echo 2 > f`
	for place, folder := range map[string]string{"copy": ".", "submodule": "art", "submodule the part didn't get": "unused", "new folder": "own"} {
		tree := prepare(t, m, p, "", "art")
		script := `mkdir -p ` + folder + ` && git config --file .gitmodules submodule.art.ignore none && git config --file .gitmodules submodule.unused.ignore none && cd ` + folder + ` && ` + plant
		if err := runInCopy(tree.Path, script); err != nil {
			t.Fatalf("%s: %v", place, err)
		}
		_ = os.Remove(filepath.Join(temp, "ran")) // the command's own Git may run it
		if err := m.PointGit(tree); err != nil {
			t.Fatalf("%s: %v", place, err)
		}
		gittest.Git(t, tree.Path, "status")
		if head := gittest.Git(t, tree.Path, "rev-parse", "HEAD"); head != tree.Base {
			t.Errorf("%s: a build tool reads %s as the copy's commit, not %s", place, head, tree.Base)
		}
		clean(t, m, p)
		if _, err := os.Stat(filepath.Join(temp, "ran")); !os.IsNotExist(err) {
			t.Errorf("%s: Git ran a program the command named", place)
		}
	}
}

// The project has one repository. A worker that made another is told so by its
// check, and once that is gone its work is committed as usual. A refused
// commit leaves nothing behind that would refuse the next one.
func TestASecondRepositoryInACopyIsRefusedUntilItGoes(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	folder := filepath.Join(root, "project")
	gittest.Repo(t, folder, gittest.Files{"README.md": "seed\n"})
	p := attach(t, m, folder)
	for name, commits := range map[string]bool{"with a commit": true, "without a commit": false} {
		tree := prepare(t, m, p, "")
		if commits {
			gittest.Repo(t, filepath.Join(tree.Path, "app"), gittest.Files{"main.txt": "one\n"})
		} else {
			gittest.Git(t, tree.Path, "init", "--quiet", "app")
		}
		gittest.Write(t, tree.Path, "notes.txt", "kept\n")
		if _, err := m.Commit(t.Context(), tree, "Part"); err == nil || !strings.Contains(err.Error(), "app") {
			t.Fatalf("%s: the check doesn't name the second repository: %v", name, err)
		}
		if err := os.RemoveAll(filepath.Join(tree.Path, "app")); err != nil {
			t.Fatal(err)
		}
		gittest.Write(t, tree.Path, "app/main.txt", "one\n")
		gittest.Write(t, tree.Path, ".env", "API_KEY=synthetic\n")
		gittest.Write(t, tree.Path, "server.txt", "-----BEGIN PRIVATE KEY-----\nsynthetic only\n")
		for _, file := range []string{".env", "server.txt"} {
			if _, err := m.Commit(t.Context(), tree, "Part"); err == nil || !strings.Contains(err.Error(), file) {
				t.Fatalf("%s: a file with keys was committed: %v", name, err)
			}
			if err := os.Remove(filepath.Join(tree.Path, file)); err != nil {
				t.Fatal(err)
			}
		}
		commit := capture(t, m, tree, "app/main.txt", "notes.txt")
		if got := gittest.Git(t, folder, "show", commit+":app/main.txt"); got != "one" {
			t.Fatalf("%s: app/main.txt = %q", name, got)
		}
	}
	// An abandoned copy with a second repository still goes, and its other
	// files are saved.
	tree := prepare(t, m, p, "")
	gittest.Git(t, tree.Path, "init", "--quiet", "app")
	gittest.Write(t, tree.Path, "notes.txt", "kept\n")
	clean(t, m, p)
	refs := strings.Fields(gittest.Git(t, folder, "for-each-ref", "--format=%(refname)", "refs/agentchat/archives/"))
	if !slices.ContainsFunc(refs, func(ref string) bool {
		return strings.HasSuffix(ref, filepath.Base(m.set(tree.Path))) && gittest.Git(t, folder, "show", ref+":notes.txt") == "kept"
	}) {
		t.Fatalf("the abandoned copy's file isn't in %q", refs)
	}
}

// expectNoCopies checks that the app's folder is empty and that Git lists
// nothing but the operator's own folder of p and its submodules.
func expectNoCopies(t *testing.T, m *Manager, p Project) {
	t.Helper()
	if entries, err := os.ReadDir(m.root); err != nil || len(entries) != 0 {
		t.Fatalf("leftovers stayed: %v %v", entries, err)
	}
	for _, repo := range repos(p) {
		if list := gittest.Git(t, repo.Repository.Folder, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
			t.Fatalf("Git still lists the app's folders:\n%s", list)
		}
	}
}
