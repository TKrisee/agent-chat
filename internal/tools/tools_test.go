package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/shell/shelltest"
)

// fakeInstaller is a stand-in for mise that knows only godot.
const fakeInstaller = `echo "$*" >> calls
case "$1" in
where) cd "installs/$2" && pwd ;;
install) test "${3%@*}" = godot || { echo "$3 not found" >&2; exit 1; } ;;
use) mkdir -p "installs/$4"; echo "$4" > used ;;
bin-paths) echo "$PWD/installs/$(cat used)" ;;
esac
`

func TestInstalledProgramsComeFirstOnThePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with space")
	tools, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(tools.mise()), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := shelltest.Program(strings.TrimSuffix(tools.mise(), ".exe"), fakeInstaller); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{filepath.Join(tools.dir, "installs", "older"), "/usr/bin", "/bin"}, string(os.PathListSeparator)))

	if found, err := tools.Find(t.Context(), "nosuch"); err == nil || !strings.Contains(found, "isn't on this computer") || !strings.Contains(err.Error(), "nosuch not found") {
		t.Fatalf("an unknown name: %q %v", found, err)
	}
	script := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ran > \"$0.ran\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"github:someone/godot", "../godot", "--help", "godot mise", script} {
		if _, err := tools.Find(t.Context(), name); err == nil {
			t.Errorf("%q was taken as a program's name", name)
		}
	}
	if _, err := os.Stat(script + ".ran"); err == nil {
		t.Fatal("looking for a program ran a file")
	}
	if !tools.Missing(t.Context(), "godot") {
		t.Fatal("godot may be installed before the customer allowed it")
	}
	tools.Allow("godot")
	if tools.Missing(t.Context(), "godot") {
		t.Fatal("the customer's yes was lost")
	}
	// The second time it is there, and after another version it comes back.
	for _, name := range []string{"godot", "godot", "godot@3", "godot"} {
		if err := tools.Install(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.ToSlash(filepath.Join(tools.dir, "installs", "godot")), "/usr/bin", "/bin"}
	if got := filepath.SplitList(filepath.ToSlash(os.Getenv("PATH"))); !slices.Equal(got, want) {
		t.Fatalf("PATH is %q, want %q", got, want)
	}
	calls, err := os.ReadFile(filepath.Join(tools.dir, "calls"))
	if err != nil || strings.Count(string(calls), "use --global --pin godot\n") != 2 {
		t.Fatalf("installed when it was there: %s %v", calls, err)
	}
}
