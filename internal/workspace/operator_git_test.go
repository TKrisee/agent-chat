package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// operatorRepo is an attached folder whose own identity is what the app's Git
// uses, as the operator's terminal would.
func operatorRepo(t *testing.T) (*Manager, Project) {
	t.Helper()
	m, root := testManager(t)
	dir := filepath.Join(root, "game")
	gittest.Repo(t, dir, gittest.Files{".gitignore": "Library/\n", "Settings.asset": "quality: 1\n", "README.md": "game\n"})
	gittest.Git(t, dir, "config", "user.name", "Operator")
	gittest.Git(t, dir, "config", "user.email", "operator@example.invalid")
	return m, attach(t, m, dir)
}

func changeByPath(t *testing.T, changes []OperatorChange, path string) OperatorChange {
	t.Helper()
	i := slices.IndexFunc(changes, func(c OperatorChange) bool { return c.Path == path })
	if i < 0 {
		t.Fatalf("%s is not listed: %+v", path, changes)
	}
	return changes[i]
}

func listOperatorChanges(t *testing.T, m *Manager, p Project) []OperatorChange {
	t.Helper()
	changes, _, err := m.OperatorChanges(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

// save runs one of the operator's choices for the files at paths.
func save(t *testing.T, m *Manager, p Project, action, message string, paths ...string) []Stash {
	t.Helper()
	stashes, err := m.SaveOperatorChanges(t.Context(), p, action, paths, message)
	if err != nil {
		t.Fatal(err)
	}
	return stashes
}

func TestOperatorChangesListsWorkButNotIgnoredFiles(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	gittest.Write(t, p.Folder, "Settings.asset", "quality: 2\n")
	gittest.Write(t, p.Folder, "Notes.md", "plan the boss fight\n")
	gittest.Write(t, p.Folder, ".env", "TOKEN=secret\n")
	gittest.Write(t, p.Folder, "Library/cache.bin", "cache")
	changes := listOperatorChanges(t, m, p)
	if len(changes) != 3 {
		t.Fatalf("want Settings.asset, Notes.md and .env, got %+v", changes)
	}
	settings := changeByPath(t, changes, "Settings.asset")
	if settings.State != "modified" || !strings.Contains(settings.Diff, "+quality: 2") {
		t.Fatalf("modified file: %+v", settings)
	}
	if notes := changeByPath(t, changes, "Notes.md"); notes.State != "untracked" || !strings.Contains(notes.Diff, "+plan the boss fight") {
		t.Fatalf("new file: %+v", notes)
	}
	if secret := changeByPath(t, changes, ".env"); secret.Diff != "" || secret.Withheld == "" {
		t.Fatalf("a credential file's contents were shown: %+v", secret)
	}
	only, _, err := m.OperatorChanges(t.Context(), p, "Notes.md", "README.md")
	if err != nil || len(only) != 1 || only[0].Path != "Notes.md" {
		t.Fatalf("want Notes.md alone, got %+v %v", only, err)
	}
}

func TestSaveOperatorChangesCommitsOnlyTheChosenFiles(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	gittest.Write(t, p.Folder, "Settings.asset", "quality: 2\n")
	gittest.Write(t, p.Folder, "Notes.md", "plan\n")
	save(t, m, p, "commit", "Add the boss fight notes\n\nAgent-Chat-Change: project-x milestone 2", "Notes.md")
	if files := gittest.Git(t, p.Folder, "show", "--name-only", "--format=", "HEAD"); files != "Notes.md" {
		t.Fatalf("committed %q", files)
	}
	if body := strings.TrimSpace(gittest.Git(t, p.Folder, "log", "-1", "--format=%an|%s|%(trailers:valueonly)")); body != "Operator|Add the boss fight notes|project-x milestone 2" {
		t.Fatalf("commit: %q", body)
	}
	if status := gittest.Git(t, p.Folder, "status", "--porcelain"); status != " M Settings.asset" {
		t.Fatalf("the other change was touched: %q", status)
	}
}

func TestSaveOperatorChangesStashesAndResetsLiterally(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	gittest.Write(t, p.Folder, "scene[1].txt", "chosen\n")
	gittest.Write(t, p.Folder, "scene1.txt", "not chosen\n")
	gittest.Write(t, p.Folder, "README.md", "edited\n")
	gittest.Write(t, p.Folder, "Settings.asset", "quality: 3\n")
	gittest.Write(t, p.Folder, "staged.txt", "chosen\n")
	gittest.Git(t, p.Folder, "add", "staged.txt")
	gittest.Git(t, p.Folder, "stash", "push", "--quiet", "-m", "The operator's own", "--", "staged.txt")
	gittest.Git(t, p.Folder, "stash", "apply", "--quiet", "--index")
	if left := save(t, m, p, "reset", "", "scene[1].txt", "README.md", "staged.txt", "gone-since.txt"); len(left) != 0 {
		t.Fatalf("files thrown away are still in the stash: %+v", left)
	}
	for _, name := range []string{"scene[1].txt", "staged.txt"} {
		if _, err := os.Stat(filepath.Join(p.Folder, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the chosen new file %s survived reset: %v", name, err)
		}
	}
	expectFile(t, p.Folder, "scene1.txt", "not chosen\n")
	expectFile(t, p.Folder, "README.md", "game\n")
	stashes := save(t, m, p, "stash", "Slop Machine: before milestone 2", "Settings.asset")
	expectFile(t, p.Folder, "Settings.asset", "quality: 1\n")
	expectFile(t, p.Folder, "scene1.txt", "not chosen\n")
	if list := gittest.Git(t, p.Folder, "stash", "list", "--format=%s"); list != "On main: Slop Machine: before milestone 2\nOn main: The operator's own" {
		t.Fatalf("stash: %q", list)
	}
	// It comes back from wherever it is in the list by then.
	gittest.Write(t, p.Folder, "README.md", "stashed later\n")
	gittest.Git(t, p.Folder, "stash", "push", "--quiet", "-m", "Later", "--", "README.md")
	for range 2 { // the second time it is back already
		if clash, err := m.BringBack(t.Context(), stashes[0]); err != nil || clash {
			t.Fatalf("bring back: %v %v", clash, err)
		}
	}
	expectFile(t, p.Folder, "Settings.asset", "quality: 3\n")
	if list := gittest.Git(t, p.Folder, "stash", "list", "--format=%s"); list != "On main: Later\nOn main: The operator's own" {
		t.Fatalf("stash after bringing it back: %q", list)
	}
}

func TestFileContentsTellAnEditFromAnUntouchedFile(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	contents := func() string {
		t.Helper()
		digest, err := m.FileContents(t.Context(), p, []string{"Notes.md", "README.md"})
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	seen := []string{contents()}
	for _, step := range []func(){
		func() { gittest.Write(t, p.Folder, "Notes.md", "first\n") },
		func() { gittest.Write(t, p.Folder, "Notes.md", "other\n") },
		func() { _ = os.Remove(filepath.Join(p.Folder, "README.md")) },
	} {
		step()
		if now := contents(); slices.Contains(seen, now) || now != contents() {
			t.Fatal("the digest does not follow the files")
		}
		seen = append(seen, contents())
	}
}

func TestSaveOperatorChangesCommitsASubmoduleThenItsPointer(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "art")
	parent := p.Folder
	gittest.Write(t, parent, "art/asset.txt", "repainted\n")
	changes := listOperatorChanges(t, m, p)
	if len(changes) != 1 || changes[0].Path != "art/asset.txt" {
		t.Fatalf("want only the submodule file, got %+v", changes)
	}
	save(t, m, p, "commit", "Repaint the asset", "art/asset.txt")
	child := gittest.Git(t, filepath.Join(parent, "art"), "rev-parse", "HEAD")
	if pin := gittest.Git(t, parent, "rev-parse", "HEAD:art"); pin != child {
		t.Fatalf("the parent pins %s, the submodule is at %s", pin, child)
	}
	if status := gittest.Git(t, parent, "status", "--porcelain"); status != "" {
		t.Fatalf("left behind: %q", status)
	}
}

func TestCarryOperatorCommitsAppliesOnlyTheChosenChange(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	start := gittest.Git(t, p.Folder, "rev-parse", "HEAD")
	gittest.Commit(t, p.Folder, gittest.Files{"Private.md": "not for the agents\n"})
	gittest.Write(t, p.Folder, "Notes.md", "plan\n")
	trailer := "Agent-Chat-Change: project-x milestone 2"
	save(t, m, p, "commit", "Add notes\n\n"+trailer, "Notes.md")
	carried, err := m.CarryOperatorCommits(t.Context(), p, start, trailer)
	if err != nil {
		t.Fatal(err)
	}
	if parent := gittest.Git(t, p.Folder, "rev-parse", carried+"^"); parent != start {
		t.Fatalf("carried onto %s, want %s", parent, start)
	}
	if files := gittest.Git(t, p.Folder, "ls-tree", "--name-only", carried); strings.Contains(files, "Private.md") || !strings.Contains(files, "Notes.md") {
		t.Fatalf("carried tree: %q", files)
	}
	if author := gittest.Git(t, p.Folder, "log", "-1", "--format=%an|%s|%(trailers)", carried); author != "Operator|Add notes|"+trailer {
		t.Fatalf("carried commit: %q", author)
	}
	if same, err := m.CarryOperatorCommits(t.Context(), p, start, "Agent-Chat-Change: project-x milestone 3"); err != nil || same != start {
		t.Fatalf("another milestone's trailer carried something: %s %v", same, err)
	}
	gittest.Write(t, p.Folder, "Notes.md", "other\n")
	gittest.Git(t, p.Folder, "add", "Notes.md")
	tree := gittest.Git(t, p.Folder, "write-tree")
	conflicting := gittest.Git(t, p.Folder, "commit-tree", tree, "-p", start, "-m", "Someone else's notes")
	gittest.Git(t, p.Folder, "reset", "--quiet", "HEAD", "--", "Notes.md")
	gittest.Write(t, p.Folder, "Notes.md", "plan\n")
	if _, err := m.CarryOperatorCommits(t.Context(), p, conflicting, trailer); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Notes.md") {
		t.Fatalf("want a conflict naming Notes.md, got %v", err)
	}
}

func TestOperatorChangesShowALinkNotItsTarget(t *testing.T) {
	t.Parallel()
	m, p := operatorRepo(t)
	outside := t.TempDir()
	gittest.Write(t, outside, "secret.txt", "outside secret\n")
	target := filepath.Join(outside, "secret.txt")
	if err := os.Symlink(target, filepath.Join(p.Folder, "link.txt")); err != nil {
		t.Fatal(err)
	}
	link := changeByPath(t, listOperatorChanges(t, m, p), "link.txt")
	if link.State != "untracked" || !strings.Contains(link.Diff, "+"+filepath.ToSlash(target)) || strings.Contains(link.Diff, "outside secret") {
		t.Fatalf("want only the link text, got %+v", link)
	}
}

func TestOperatorChangesCommitAStagedSubmodulePointer(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "art")
	parent, art := p.Folder, filepath.Join(p.Folder, "art")
	before, _ := m.FileContents(t.Context(), p, []string{"art"})
	gittest.Write(t, art, "asset.txt", "operator's commit\n")
	gittest.Git(t, art, "commit", "-qam", "Operator's own child commit")
	if after, err := m.FileContents(t.Context(), p, []string{"art"}); err != nil || after == before {
		t.Fatalf("a moved submodule looks unchanged: %v", err)
	}
	gittest.Git(t, parent, "add", "art")
	staged := gittest.Git(t, parent, "rev-parse", ":art")
	if pointer := changeByPath(t, listOperatorChanges(t, m, p), "art"); pointer.State != "pointer" {
		t.Fatalf("the staged pointer: %+v", pointer)
	}
	save(t, m, p, "commit", "Pin art", "art")
	if gittest.Git(t, parent, "rev-parse", "HEAD:art") != staged {
		t.Fatal("the pointer was not committed like any other change")
	}
}

// The operator's chosen commit travels to the agents and out again exactly
// once, with pushing off: the delivery is measured from the carried commit.
func TestOperatorCommitReachesWorkersAndPublishesLocallyOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, _ := onlineProject(t)
	anchor, err := m.InternalTip(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, p.Folder, "Notes.md", "plan\n")
	trailer := "Agent-Chat-Change: project-x milestone 1"
	save(t, m, p, "commit", "Add notes\n\n"+trailer, "Notes.md")
	carried, err := m.CarryOperatorCommits(ctx, p, anchor, trailer)
	if err != nil || carried != gittest.Git(t, p.Folder, "rev-parse", "HEAD") {
		t.Fatalf("the agents don't start from the operator's own commit: %s %v", carried, err)
	}
	if err := m.Advance(ctx, p, anchor, carried); err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, p, carried)
	expectFile(t, tree.Path, "Notes.md", "plan\n")
	gittest.Write(t, tree.Path, "result.txt", "done\n")
	change := integrate(t, m, p, capture(t, m, tree, "result.txt"))
	d := prepareDelivery(t, m, p, carried, change.Commit)
	deliver(t, m, p, d)
	if history := gittest.Git(t, p.Folder, "log", "--format=%H", "--", "Notes.md"); strings.Count(history, "\n") != 0 || history == "" {
		t.Fatalf("Notes.md is in the operator's history more than once: %q", history)
	}
	if head := gittest.Git(t, p.Folder, "rev-parse", "HEAD"); head != d.Candidate {
		t.Fatalf("published %s, want %s", head, d.Candidate)
	}
	if files := gittest.Git(t, p.Folder, "diff", "--name-only", "HEAD^", "HEAD"); files != "result.txt" {
		t.Fatalf("the delivered commit changes %q", files)
	}
}

// A folder that is no longer the attached submodule is never looked into.
func TestOperatorChangesRefuseASubmoduleReplacedByAnotherRepository(t *testing.T) {
	t.Parallel()
	m, p, _ := submoduleProject(t, "art")
	art := filepath.Join(p.Folder, "art")
	if err := os.Rename(art, p.Folder+"-art-away"); err != nil {
		t.Fatal(err)
	}
	gittest.Repo(t, art, gittest.Files{"readme.txt": "another repository\n"})
	gittest.Write(t, art, "Notes.md", "its own change\n")
	if _, _, err := m.OperatorChanges(t.Context(), p); !errors.Is(err, ErrPending) || !strings.Contains(err.Error(), "art") {
		t.Fatalf("want a refusal naming art, got %v", err)
	}
}
