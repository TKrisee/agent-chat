package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWarmCheckRefreshRetainsCacheAndUnchangedFiles(t *testing.T) {
	m, root := testManager(t)
	ctx := t.Context()
	project, err := m.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	first := prepare(t, m, project, project.InitialTip)
	writeFile(t, first.Path, ".gitignore", "cache/\n")
	writeFile(t, first.Path, "stable.txt", "stay the same\n")
	writeFile(t, first.Path, "app.txt", "version one\n")
	base := capture(t, m, first, ".gitignore", "stable.txt", "app.txt")

	candidate := prepare(t, m, project, base)
	writeFile(t, candidate.Path, "app.txt", "version two\n")
	writeFile(t, candidate.Path, "target-change.txt", "includes target changes\n")
	tip := capture(t, m, candidate, "app.txt", "target-change.txt")

	warm, release, err := m.AcquireCheck(ctx, project, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.AcquireCheck(ctx, project, tip); !errors.Is(err, ErrPending) {
		t.Fatalf("concurrent checkout lease was allowed: %v", err)
	}
	persistedTime := time.Unix(1_700_000_000, 0)
	stable := filepath.Join(warm.Path, "stable.txt")
	if err := os.Chtimes(stable, persistedTime, persistedTime); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(warm.Path, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, cache, "artifact", "build output\n")
	writeFile(t, cache, ".gitignore", "vendor-managed rule\n")
	cacheFile := filepath.Join(cache, "artifact")
	if err := os.Chtimes(cacheFile, persistedTime, persistedTime); err != nil {
		t.Fatal(err)
	}
	writeFile(t, warm.Path, "app.txt", "check-only tracked edit\n")
	runGit(t, m, warm.Path, "add", "--", "app.txt")
	writeFile(t, warm.Path, "leftover.txt", "check-only untracked output\n")
	if err := os.Mkdir(filepath.Join(warm.Path, "shadow"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, warm.Path, "shadow/.gitignore", ".gitignore\nleftover.txt\n")
	writeFile(t, warm.Path, "shadow/leftover.txt", "hidden by a check-created rule\n")
	if got := runGit(t, m, warm.Path, "status", "--porcelain", "--untracked-files=all"); strings.Contains(got, "shadow/") {
		t.Fatalf("fixture rule did not hide its own output: %s", got)
	}
	if err := release(true); err != nil {
		t.Fatal(err)
	}

	// Reopen the manager to exercise the durable checkout registry.
	next, err := New(m.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Close() })
	reused, releaseAgain, err := next.AcquireCheck(ctx, project, tip)
	if err != nil {
		t.Fatal(err)
	}
	if reused.Path != warm.Path || reused.Identity != warm.Identity || reused.Base != tip {
		t.Fatalf("did not refresh original checkout to exact tip: %+v", reused)
	}
	expectFile(t, reused.Path, "app.txt", "version two\n")
	expectFile(t, reused.Path, "target-change.txt", "includes target changes\n")
	expectFile(t, cache, "artifact", "build output\n")
	expectFile(t, cache, ".gitignore", "vendor-managed rule\n")
	for _, path := range []string{stable, cacheFile} {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Equal(persistedTime) {
			t.Fatalf("refresh changed timestamp for %s: %v, %v", path, info, err)
		}
	}
	if _, err := os.Stat(filepath.Join(reused.Path, "leftover.txt")); !os.IsNotExist(err) {
		t.Fatalf("untracked check output leaked into the next check: %v", err)
	}
	for _, path := range []string{"shadow/.gitignore", "shadow/leftover.txt"} {
		if _, err := os.Stat(filepath.Join(reused.Path, path)); !os.IsNotExist(err) {
			t.Fatalf("a check-created ignore rule or its hidden output leaked: %s (%v)", path, err)
		}
	}
	if got := runGit(t, next, project.Folder, "rev-parse", "HEAD"); got != project.InitialTip {
		t.Fatalf("warm check modified target checkout: %s", got)
	}
	if got := runGit(t, next, reused.Path, "status", "--porcelain"); got != "" {
		t.Fatalf("warm checkout has publication-visible edits: %s", got)
	}
	if err := releaseAgain(true); err != nil {
		t.Fatal(err)
	}
	collision := prepare(t, m, project, tip)
	writeFile(t, collision.Path, ".gitignore", "")
	if err := os.Mkdir(filepath.Join(collision.Path, "cache"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, collision.Path, "cache/artifact", "incoming tracked file\n")
	collisionTip := capture(t, m, collision, ".gitignore", "cache/artifact")
	if _, _, err := m.AcquireCheck(ctx, project, collisionTip); err == nil {
		t.Fatal("refresh overwrote an ignored cached file with an incoming tracked file")
	}
	expectFile(t, cache, "artifact", "build output\n")
	if got := runGit(t, m, reused.Path, "rev-parse", "HEAD"); got != tip {
		t.Fatalf("failed refresh changed check HEAD: %s", got)
	}
	_, releaseUncertain, err := m.AcquireCheck(ctx, project, tip)
	if err != nil {
		t.Fatal(err)
	}
	if err := releaseUncertain(false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.AcquireCheck(ctx, project, tip); !errors.Is(err, ErrPending) {
		t.Fatalf("reopened a checkout whose previous check was not reaped: %v", err)
	}
}
