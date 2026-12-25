// Package gittest gives tests the Git setup an operator has by hand: a
// private HOME whose global config holds an identity and, when git-lfs is
// installed, the filters `git lfs install` writes, and real repositories
// made with it. The computer's own Git settings stay out. For tests only.
package gittest

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Main runs the package's tests under the private home, which has no personal
// skills either.
func Main(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	home, err := os.MkdirTemp("", "slop-machine-git-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(home)
	config := filepath.Join(home, ".gitconfig")
	identity := "[user]\n\tname = Slop Machine Test\n\temail = test@example.invalid\n"
	if err := os.WriteFile(config, []byte(identity), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	os.Setenv("GIT_CONFIG_GLOBAL", config)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if _, err := exec.LookPath("git-lfs"); err == nil {
		if out, err := exec.Command("git", "lfs", "install", "--skip-repo").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "git lfs install: %v: %s\n", err, out)
			return 1
		}
	}
	return m.Run()
}

// Files are a repository's files by name.
type Files map[string]string

// Git runs git in dir and returns its output without the line breaks at its
// end.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	var stderr strings.Builder
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stderr = dir, &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v\n%s%s", strings.Join(args, " "), err, out, stderr.String())
	}
	return strings.TrimRight(string(out), "\n")
}

// Write writes a file in dir and makes the folders on the way.
func Write(t testing.TB, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Commit writes files into the repository in dir, commits them and returns
// the commit.
func Commit(t testing.TB, dir string, files Files) string {
	t.Helper()
	names := slices.Sorted(maps.Keys(files))
	for _, name := range names {
		Write(t, dir, name, files[name])
	}
	Git(t, dir, append([]string{"add", "--"}, names...)...)
	Git(t, dir, "commit", "--quiet", "-m", "Change "+strings.Join(names, ", "))
	return Git(t, dir, "rev-parse", "HEAD")
}

// Repo makes dir a repository on main with files as its first commit and
// returns the commit.
func Repo(t testing.TB, dir string, files Files) string {
	t.Helper()
	initialize(t, dir)
	return Commit(t, dir, files)
}

func initialize(t testing.TB, dir string, options ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, append([]string{"init", "--quiet", "--initial-branch=main", "--template="}, options...)...)
}

// SubmoduleParent makes parent a repository whose children are Git
// submodules kept in its .git/modules, each with a committed asset.txt, and
// returns each child's commit.
func SubmoduleParent(t testing.TB, parent string, children ...string) map[string]string {
	t.Helper()
	initialize(t, parent)
	modules := filepath.Join(parent, ".git", "modules")
	commits := map[string]string{}
	for _, name := range children {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(modules, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		initialize(t, child, "--separate-git-dir", filepath.Join(modules, name))
		commits[name] = Commit(t, child, Files{"asset.txt": "original\n"})
		Git(t, parent, "config", "--file", ".gitmodules", "submodule."+name+".path", name)
		Git(t, parent, "config", "--file", ".gitmodules", "submodule."+name+".url", "https://example.invalid/"+name)
		Git(t, parent, "update-index", "--add", "--cacheinfo", "160000,"+commits[name]+","+name)
	}
	if len(children) != 0 {
		Git(t, parent, "add", ".gitmodules")
	}
	Git(t, parent, "commit", "--quiet", "--allow-empty", "-m", "Add submodules")
	return commits
}
