package checks

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestHomeAndWarmLinkProfile(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, warm := filepath.Join(home, "work"), filepath.Join(home, "source")
	for _, dir := range []string{work, warm} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	repo := repositoryPaths{work: work, pointer: filepath.Join(work, ".git"), git: filepath.Join(home, "git", "work"), common: filepath.Join(home, "git")}
	if err := repo.configureWorkspace(true, []string{warm, warm}); err != nil {
		t.Fatal(err)
	}
	profile, err := runProfile(repo, tool{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for path, grant := range map[string]string{home: "read", warm: "read", work: "write", repo.pointer: "deny", repo.common: "deny"} {
		if strings.Count(string(profile), strconv.Quote(path)+" = "+strconv.Quote(grant)+"\n") != 1 {
			t.Errorf("expected a single %s grant for %s", grant, filepath.Base(path))
		}
	}
	for _, overlap := range []string{work, home, repo.common} {
		if err := repo.configureWorkspace(false, []string{overlap}); err == nil {
			t.Errorf("accepted overlapping link root %s", filepath.Base(overlap))
		}
	}
}
