//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// The login entry goes under the home folder, which go-autostart reads when
// the program starts, so the test runs itself again with a temporary home.
func TestStartOnLoginAddsAndRemovesTheSystemsEntry(t *testing.T) {
	home := os.Getenv("SLOP_MACHINE_LOGIN_HOME")
	if home == "" {
		home = t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^TestStartOnLoginAddsAndRemovesTheSystemsEntry$", "-test.v")
		cmd.Env = append(os.Environ(), "SLOP_MACHINE_LOGIN_HOME="+home, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PASS") {
			t.Fatalf("login fixture: %v\n%s", err, out)
		}
		return
	}
	if os.Getenv("HOME") != home {
		t.Fatal("the fixture must not touch the real home folder")
	}
	data := filepath.Join(home, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/fixture/bin"+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A test build and its data sit in temporary folders: no entry may point there.
	runtime := New(Config{Executable: executable, DataDirectory: data, ManageLogin: true})
	if err := runtime.SetLoginPreference(true); err != nil {
		t.Fatal(err)
	}
	if entries := loginEntries(home); len(entries) != 0 {
		t.Fatalf("a temporary build left a login entry: %v", entries)
	}
	// Installed where the system keeps it (the fixture stands in for one).
	temporaryFolders = func() []string { return nil }
	if err := runtime.SetLoginPreference(true); err != nil {
		t.Fatal(err)
	}
	entries := loginEntries(home)
	if len(entries) != 1 {
		t.Fatalf("login entries: %v", entries)
	}
	written, err := os.ReadFile(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	wants := []string{"--login-launch", "--data-dir", "--enable-agent-runs=false"}
	if goruntime.GOOS == "darwin" {
		info, err := os.ReadFile("../../packaging/macos/Info.plist")
		if err != nil {
			t.Fatal(err)
		}
		_, id, _ := strings.Cut(string(info), "<key>CFBundleIdentifier</key>")
		wants = append(wants, "<key>AssociatedBundleIdentifiers</key>", strings.TrimSpace(strings.Split(id, "\n")[1])) // the app's name and icon
	}
	for _, want := range wants {
		if !strings.Contains(string(written), want) {
			t.Fatalf("login entry lacks %q:\n%s", want, written)
		}
	}
	wanted := os.Getenv("PATH")
	t.Setenv("PATH", "/usr/bin") // what a login session may give
	if goruntime.GOOS == "windows" {
		wanted = "/usr/bin" // the whole one there
	}
	if err := UseLoginPath(data); err != nil || os.Getenv("PATH") != wanted {
		t.Fatalf("started at login with PATH %q, want %q: %v", os.Getenv("PATH"), wanted, err)
	}
	if err := runtime.SetLoginPreference(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entries[0]); !os.IsNotExist(err) {
		t.Fatalf("login entry left behind: %v", err)
	}
}

func loginEntries(home string) []string {
	var entries []string
	_ = filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(entry.Name(), "com.agentchat.local.") {
			entries = append(entries, path)
		}
		return nil
	})
	return entries
}
