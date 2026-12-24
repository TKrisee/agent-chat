package runner

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Multi-folder workers open on every OS: siblings stay readable and are kept
// out of every write path by the CLI's own scoping.
func TestCompositeReadRootsOpenOnEveryOS(t *testing.T) {
	work, sibling := canonicalTempDir(t), canonicalTempDir(t)
	worker := SessionOptions{Role: "worker", CWD: work, WritableRoot: work, CompositeReadRoots: []string{sibling}, AllowWorkerNetwork: true}
	if err := validateCompositeReadRoots(worker); err != nil {
		t.Fatalf("composite read roots refused on %s: %v", runtime.GOOS, err)
	}
	for name, opts := range map[string]SessionOptions{
		"overlapping": {Role: "worker", CWD: work, WritableRoot: work, CompositeReadRoots: []string{work}},
		"relative":    {Role: "worker", CWD: work, WritableRoot: work, CompositeReadRoots: []string{"sibling"}},
	} {
		if validateCompositeReadRoots(opts) == nil {
			t.Fatalf("%s composite read root was accepted", name)
		}
	}

	claude := &Claude{channels: make(map[*claudeChannel]bool)}
	channel, err := claude.Open(t.Context(), worker)
	if err != nil {
		t.Fatalf("Claude multi-folder worker refused on %s: %v", runtime.GOOS, err)
	}
	args, err := channel.(*claudeChannel).args([]byte(echoSchema))
	if err != nil {
		t.Fatal(err)
	}
	addDir := slices.Index(args, "--add-dir")
	if addDir < 0 || args[addDir+1] != sibling {
		t.Fatalf("sibling is not a Claude read root: %v", args)
	}
	var settings struct {
		Permissions struct{ Allow, Deny []string }
		Sandbox     struct{ Filesystem struct{ DenyWrite []string } }
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	rule := "/" + claudeRulePath(sibling)
	if !slices.Contains(settings.Permissions.Deny, "Edit("+rule+")") || !slices.Contains(settings.Permissions.Deny, "Edit("+rule+"/**)") ||
		!slices.Contains(settings.Permissions.Allow, "Edit(/"+claudeRulePath(work)+"/**)") {
		t.Fatalf("Claude file tools may write the sibling: %+v", settings.Permissions)
	}
	if !slices.Contains(settings.Sandbox.Filesystem.DenyWrite, sibling) {
		t.Fatalf("Claude shells may write the sibling: %v", settings.Sandbox.Filesystem.DenyWrite)
	}
}

func TestClaudeRulePathUsesClaudesPOSIXForm(t *testing.T) {
	path, want := "/work/app", "/work/app"
	if runtime.GOOS == "windows" {
		path, want = `C:\Users\alice\app`, "/c/Users/alice/app"
	}
	if got := claudeRulePath(path); got != want {
		t.Fatalf("claudeRulePath(%q) = %q, want %q", path, got, want)
	}
}
