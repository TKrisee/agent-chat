package workspace

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func TestHistoryShowsCommitsAndWhatDiffers(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{"level.txt": "one\n", "notes.txt": "a\n"})
	first := gittest.Git(t, folder, "rev-parse", "HEAD")
	gittest.Commit(t, folder, gittest.Files{"level.txt": "two\n", ".env": "KEY=1\n", "web/.env.local": "KEY=2\n"})
	second := gittest.Git(t, folder, "rev-parse", "HEAD")
	gittest.Commit(t, folder, gittest.Files{"notes.txt": "b\n"})
	p := attach(t, m, folder)
	history := func(commit, other, path string) string {
		t.Helper()
		out, err := m.History(t.Context(), p, commit, other, path)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if log := history("", "", ""); strings.Count(log, "\n") != 3 {
		t.Fatalf("want the three commits:\n%s", log)
	}
	if log := history("", "", "level.txt"); strings.Count(log, "\n") != 2 || !strings.Contains(log, second[:7]) {
		t.Fatalf("want the two commits of the file:\n%s", log)
	}
	if shown := history(second, "", ""); !strings.Contains(shown, "+two") || strings.Contains(shown, "notes.txt") || strings.Contains(shown, "KEY") {
		t.Fatalf("want what the commit changed:\n%s", shown)
	}
	if diff := history(first, "HEAD", "notes.txt"); !strings.Contains(diff, "+b") || strings.Contains(diff, "level.txt") {
		t.Fatalf("want what differs in the file:\n%s", diff)
	}
	if out, err := m.History(t.Context(), p, "--output="+filepath.Join(root, "made"), "", ""); err == nil {
		t.Fatalf("an option was taken for a commit: %s", out)
	}
}
