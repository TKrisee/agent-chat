package checkscratch

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"testing"
)

func TestTempClearEmptiesAndCloseRemoves(t *testing.T) {
	temp, err := NewTemp("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = temp.Close() })
	if runtime.GOOS != "windows" && len(temp.Path) >= 32 {
		t.Fatalf("temporary folder is too long for a socket path: %s", temp.Path)
	}
	if err := os.MkdirAll(filepath.Join(temp.Path, "sub", "deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp.Path, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := temp.Clear(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(temp.Path); err != nil || len(entries) != 0 {
		t.Fatalf("a turn's files outlived it: %v %v", entries, err)
	}
	if err := temp.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(temp.Path); !os.IsNotExist(err) {
		t.Fatalf("temporary folder remained: %v", err)
	}
}

// The next start removes the run folders a crash left for its data folder.
// Another data folder's runs, such as a preview's, and runs without an
// owner stay.
func TestOwnerRemovesTheRunFoldersACrashLeft(t *testing.T) {
	data := t.TempDir()
	owner, err := Owner(data)
	if err != nil {
		t.Fatal(err)
	}
	other := owner
	for i := 0; other == owner; i++ {
		if other, err = Owner(filepath.Join(data, "preview", strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{8,}-$`).MatchString(owner) {
		t.Fatalf("owner %q has fewer than 8 hex characters, so another data folder's runs could share it", owner)
	}
	crashed, err := NewTemp(owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = crashed.Close() })
	// macOS allows 104 bytes for a socket path; the run folder leaves 64 of
	// them for the run's own sockets.
	if runtime.GOOS != "windows" && len(crashed.Path) > 40 {
		t.Fatalf("run folder is too long for a socket path: %s", crashed.Path)
	}
	modules := filepath.Join(crashed.Path, "go-mod")
	if err := os.Mkdir(modules, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modules, "module.zip"), []byte("module"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modules, 0o500); err != nil {
		t.Fatal(err)
	}
	var running []*Temp
	for _, name := range []string{other, ""} {
		temp, err := NewTemp(name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = temp.Close() })
		running = append(running, temp)
	}
	if again, err := Owner(data); err != nil || again != owner {
		t.Fatalf("restart: %q %v", again, err)
	}
	if _, err := os.Stat(crashed.Path); !os.IsNotExist(err) {
		t.Fatalf("the crashed run's folder outlived the restart: %v", err)
	}
	for _, temp := range running {
		if _, err := os.Stat(temp.Path); err != nil {
			t.Fatalf("another owner's run folder was removed: %v", err)
		}
	}
}

func TestRemoveAllFollowsNoLink(t *testing.T) {
	outside, dir := t.TempDir(), filepath.Join(t.TempDir(), "run")
	kept := filepath.Join(outside, "kept")
	if err := errors.Join(os.Mkdir(kept, 0o500), os.MkdirAll(filepath.Join(dir, "cache"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip("this account can't make links")
	}
	if err := errors.Join(os.Chmod(filepath.Join(dir, "cache"), 0o500), RemoveAll(dir), RemoveAll(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the folder stayed: %v", err)
	}
	if info, err := os.Stat(kept); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o500 {
		t.Fatalf("the folder the link leads to changed: %v %v", info, err)
	}
}
