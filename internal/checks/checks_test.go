package checks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileRetainsNarrowRoots(t *testing.T) {
	r := repositoryPaths{
		work: "/tmp/owned worktree", pointer: "/tmp/owned worktree/.git",
		git: "/tmp/metadata/.git/worktrees/probe", common: "/tmp/metadata/.git",
	}
	profile, err := runProfile(r, tool{root: "/opt/local/Node \"Profile\""}, []string{"/tmp/private"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`":root" = "deny"`, `":slash_tmp" = "deny"`, `":tmpdir" = "deny"`,
		`"/tmp/owned worktree" = "write"`, `"/tmp/owned worktree/.git" = "deny"`,
		`"/tmp/metadata/.git" = "deny"`, `"/tmp/private" = "deny"`,
		`"/opt/local/Node \"Profile\"" = "read"`, `enabled = false`,
	} {
		if !strings.Contains(string(profile), line) {
			t.Errorf("profile missing %s", line)
		}
	}
	if _, err := runProfile(r, tool{root: r.work}, nil, false); err == nil {
		t.Fatal("accepted overlapping grants")
	}
}

func TestOfflinePreparationRejectsUnsupportedInputs(t *testing.T) {
	if err := goManifest([]byte("module example.invalid/work\n\ngo 1.24\n")); err != nil {
		t.Fatal(err)
	}
	if err := goManifest([]byte("module example.invalid/work\nreplace github.com/example/pkg => ../outside\n")); err == nil {
		t.Fatal("allowed local Go replacement")
	}
	lock := []byte(`{"lockfileVersion":3,"packages":{"":{"name":"probe"}}}`)
	if err := npmManifest([]byte(`{"name":"probe","dependencies":{}}`), lock); err != nil {
		t.Fatal(err)
	}
	if err := npmManifest([]byte(`{"name":"probe","dependencies":{"foo":"file:../../private"}}`), lock); err == nil {
		t.Fatal("allowed local package")
	}
	if err := npmManifest([]byte(`{"name":"probe"}`), []byte(`{"lockfileVersion":3,"packages":{"":{},"node_modules/foo":{"resolved":"https://invalid.invalid/foo"}}}`)); err == nil {
		t.Fatal("allowed remote cache input")
	}
}

func TestInstalledSandboxProfiles(t *testing.T) {
	if os.Getenv("AGENTCHAT_CHECKS_LIVE") != "1" {
		t.Skip("requires explicit opt-in to installed sandbox and local loopback probe")
	}
	e, err := New(Config{DataDir: filepath.Join(t.TempDir(), "private")})
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range []Toolchain{ToolchainGo, ToolchainNode} {
		t.Run(string(chain), func(t *testing.T) {
			if err := e.Probe(t.Context(), chain); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRemovePreparationLeavesExternalFilesUntouched(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	module := filepath.Join(stage, "modules", "example.invalid", "offline@v1.0.0")
	external := filepath.Join(root, "outside")
	writeFixture(t, filepath.Join(module, "go.mod"), []byte("module example.invalid/offline"))
	writeFixture(t, filepath.Join(external, "marker"), []byte("outside"))
	if err := os.Symlink(external, filepath.Join(module, "external-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(module, 0500); err != nil {
		t.Fatal(err)
	}
	if err := removePreparation(stage); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("stage remains: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(external, "marker")); err != nil || string(data) != "outside" {
		t.Fatalf("external marker changed: %q, %v", data, err)
	}
}

func TestSandboxLauncherVersionFloor(t *testing.T) {
	for version, want := range map[string]bool{
		"codex-cli 0.177.0": false, "codex-cli 0.177.1": true, "codex-cli 0.178.0": true,
		"codex-cli 1.0.0": true, "codex-cli 0.178.0-experimental": false, "unrecognized": false,
	} {
		if got := supportedLauncherVersion(version); got != want {
			t.Errorf("%s accepted=%t, want %t", version, got, want)
		}
	}
}

func TestCheckCleanupInvalidatesReplacedDirectory(t *testing.T) {
	root := t.TempDir()
	scratch := filepath.Join(root, "check-scratch")
	external := filepath.Join(root, "replacement")
	writeFixture(t, filepath.Join(scratch, "private"), []byte("scratch"))
	writeFixture(t, filepath.Join(external, "marker"), []byte("outside"))
	owned, err := os.Lstat(scratch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(scratch, filepath.Join(root, "retained")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, scratch); err != nil {
		t.Fatal(err)
	}
	result := Result{Passed: true}
	var runErr error
	cleanupCheckDirectory(scratch, owned, &result, &runErr)
	if result.Passed || runErr == nil || !strings.Contains(runErr.Error(), "quarantine") {
		t.Fatalf("cleanup passed: %+v %v", result, runErr)
	}
	if data, err := os.ReadFile(filepath.Join(external, "marker")); err != nil || string(data) != "outside" {
		t.Fatalf("external marker changed: %q, %v", data, err)
	}
}

func TestCheckCleanupRemovesOwnedReadOnlyDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "node_modules")
	child := filepath.Join(root, "dependency")
	writeFixture(t, filepath.Join(child, "index.js"), []byte("module.exports = true"))
	if err := os.Chmod(child, 0500); err != nil {
		t.Fatal(err)
	}
	owned, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	result := Result{Passed: true}
	var runErr error
	cleanupCheckDirectory(root, owned, &result, &runErr)
	if !result.Passed || runErr != nil {
		t.Fatalf("cleanup failed: %+v %v", result, runErr)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("owned directory remains: %v", err)
	}
}
