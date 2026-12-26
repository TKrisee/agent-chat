package checks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/shell/shelltest"
)

// The test binary is also a program that stays until it is ended: it writes
// its process ID in the file it is given.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "stay" {
		_ = os.WriteFile(os.Args[2], []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func stay(marker string) string {
	return strconv.Quote(os.Args[0]) + " stay " + strconv.Quote(marker)
}

func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

// standInCodex makes sure there is a Codex to find. These tests don't run it.
func standInCodex(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if _, err := shelltest.Program(filepath.Join(bin, "codex"), "exit 1\n"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+bin)
}

// fixture is an executor and a check request in a worker folder, run
// outside the sandbox with the project's approval.
func fixture(t *testing.T) (*Executor, Request, string) {
	t.Helper()
	caches, err := os.UserCacheDir() // in no temp folder: every run can add files to /tmp
	if err == nil {
		err = os.MkdirAll(caches, 0o700)
	}
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(caches, "slop-machine-checks-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if root, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", "") // the cache folder is the one of HOME
	work := filepath.Join(root, "copy", "project")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	standInCodex(t)
	executor, err := New(Config{DataDir: filepath.Join(root, "data"), Programs: filepath.Dir(work)})
	if err != nil {
		t.Fatal(err)
	}
	return executor, Request{Worktree: work, TreeID: "tree", Timeout: time.Minute, ChecksOutsideSandbox: true}, root
}

// A run's scratch folder that a crash left goes when the app starts.
func TestNewRemovesTheScratchACrashLeft(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	leftover := filepath.Join(data, "run-crashed", "home")
	if err := os.MkdirAll(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	standInCodex(t)
	if _, err := New(Config{DataDir: data}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(leftover)); !os.IsNotExist(err) {
		t.Fatalf("a crashed run's scratch outlived the start: %v", err)
	}
}

func TestCheckRunsOnlyOnASubmittedTree(t *testing.T) {
	executor, req, _ := fixture(t)
	req.Command, req.TreeID = "true", ""
	if _, err := executor.Run(t.Context(), req); err == nil {
		t.Fatal("a check ran without a commit")
	}
}

func TestOutsideCheckGetsOnlyItsOwnFolders(t *testing.T) {
	executor, req, root := fixture(t)
	setHome(t, filepath.Join(root, "operator-home"))
	t.Setenv("TMPDIR", root)
	t.Setenv("SLOP_MACHINE_PRIVATE_TEST_SECRET", "synthetic-secret")
	req.Cache = filepath.Join(root, "cache")
	marker, outside := filepath.Join(req.Cache, "temp-path"), filepath.Join(root, "outside")
	req.Command = `test -z "${SLOP_MACHINE_PRIVATE_TEST_SECRET-}" && test -d "$HOME" && test "$HOME" != ` + strconv.Quote(os.Getenv("HOME")) +
		` && test "$TMPDIR" = "$TMP" && test "$TMPDIR" = "$TEMP"` +
		` && ! echo x > ` + strconv.Quote(outside) + ` && echo x > "$HOME/x" && echo x > "$TMPDIR/x" && printf %s "$TMPDIR" > ` + strconv.Quote(marker)
	result, err := executor.Run(t.Context(), req)
	if err != nil || !result.Passed || !result.OutsideSandbox || result.TreeID != req.TreeID || result.Command != req.Command {
		t.Fatalf("approved check failed: %+v %v", result, err)
	}
	temp, err := os.ReadFile(marker)
	if err != nil || strings.HasPrefix(string(temp), root) || runtime.GOOS != "windows" && len(temp) >= 32 {
		t.Fatalf("the check did not get its own TMPDIR: %q %v", temp, err)
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("a check outside the sandbox wrote outside its folders: %v", err)
	}
	if _, err := os.Lstat(string(temp)); !os.IsNotExist(err) {
		t.Fatalf("the check's TMPDIR outlived the run: %v", err)
	}
	if leftovers, _ := os.ReadDir(executor.dataDir); len(leftovers) != 0 {
		t.Fatalf("the check's scratch outlived the run: %v", leftovers)
	}
}

func TestOutsideCheckUsesTheHomeFolderOnlyWhenSwitchedOn(t *testing.T) {
	executor, req, root := fixture(t)
	home := filepath.Join(root, "operator-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	setHome(t, home)
	req.Command = `test "$HOME" = ` + strconv.Quote(home) + ` && ! touch "$HOME/x"`
	if result, err := executor.Run(t.Context(), req); err != nil || result.Passed {
		t.Fatalf("a check got the home folder while it was off: %+v %v", result, err)
	}
	req.UseHomeFolder = true
	if result, err := executor.Run(t.Context(), req); err != nil || !result.Passed {
		t.Fatalf("a check didn't get the home folder while it was on: %+v %v", result, err)
	}
}

// The home folder has ordinary content, such as links to settings kept
// elsewhere, some of them to nothing.
func TestSandboxedCheckReadsNothingOfTheHomeFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("these runs get the write fence there, which lets them read the home folder")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("it needs Codex's own sandbox")
	}
	executor, req, root := fixture(t)
	home, outside := filepath.Join(root, "operator-home"), filepath.Join(root, "outside")
	secret := filepath.Join(home, "secret")
	if err := errors.Join(os.MkdirAll(filepath.Join(home, ".ssh"), 0o700), os.WriteFile(secret, nil, 0o600),
		os.Symlink(secret, filepath.Join(home, "link")), os.Symlink("nowhere", filepath.Join(home, "gone"))); err != nil {
		t.Fatal(err)
	}
	setHome(t, home)
	req.ChecksOutsideSandbox = false
	req.Command = `echo x > here && echo x > "$HOME/x" && echo x > "$TMPDIR/x" && ! echo x > ` + strconv.Quote(outside) +
		` && ! cat ` + strconv.Quote(secret) + ` && ! cat ` + strconv.Quote(filepath.Join(home, "link")) + ` && ! ls ` + strconv.Quote(filepath.Join(home, ".ssh"))
	if result, err := executor.Run(t.Context(), req); err != nil || !result.Passed || result.OutsideSandbox {
		t.Fatalf("sandboxed check: %+v %v", result, err)
	}
	// A project that uses the home folder still can't read the app's private files.
	executor.private, req.UseHomeFolder = filepath.Join(home, ".ssh"), true
	req.Command = `cat ` + strconv.Quote(secret) + ` && ! ls ` + strconv.Quote(executor.private)
	if result, err := executor.Run(t.Context(), req); err != nil || !result.Passed {
		t.Fatalf("sandboxed check with the home folder: %+v %v", result, err)
	}
}

func TestOutsideCheckCancelsItsProcessGroup(t *testing.T) {
	executor, req, _ := fixture(t)
	marker := filepath.Join(req.Worktree, "started")
	req.Command = stay(marker) + " & wait"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	started := time.Now()
	result, err := executor.Run(ctx, req)
	if err != nil || !result.Cancelled || result.Passed || time.Since(started) > 30*time.Second {
		t.Fatalf("a cancelled check was not stopped: %+v %v", result, err)
	}
}

func TestWhatACommandLeavesRunningEndsWithIt(t *testing.T) {
	executor, req, _ := fixture(t)
	marker := filepath.Join(req.Worktree, "started")
	req.Command = stay(marker) + " >/dev/null 2>&1 & until test -s " + strconv.Quote(marker) + "; do :; done"
	result, err := executor.Run(t.Context(), req)
	if err != nil || !result.Passed {
		t.Fatalf("check: %+v %v", result, err)
	}
	record, _ := os.ReadFile(marker)
	pid, err := strconv.Atoi(string(record))
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); shelltest.Running(pid); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			t.Fatal("a process outlived its command")
		}
	}
}

func TestCheckTimesOut(t *testing.T) {
	executor, req, _ := fixture(t)
	req.Timeout, req.Command = 200*time.Millisecond, stay(filepath.Join(req.Worktree, "started"))
	if result, err := executor.Run(t.Context(), req); err != nil || !result.TimedOut || result.Passed {
		t.Fatalf("check outlived its timeout: %+v %v", result, err)
	}
}

func TestWorkerCommandOutsideTheSandbox(t *testing.T) {
	executor, req, root := fixture(t)
	turn := filepath.Join(root, "turn")
	req.TreeID, req.TurnHome, req.TurnTemp = "", filepath.Join(turn, "home"), filepath.Join(turn, "tmp")
	if err := errors.Join(os.MkdirAll(req.TurnHome, 0o700), os.Mkdir(req.TurnTemp, 0o700)); err != nil {
		t.Fatal(err)
	}
	req.Command = `echo x >> "$HOME/seen"; echo x >> "$TMPDIR/seen"; printf '%s\n' "$HOME" "$TMPDIR" "$PWD"`
	denied := req
	denied.ChecksOutsideSandbox = false
	if result, err := executor.RunWorkerCommand(t.Context(), denied); err == nil || result.OutsideSandbox {
		t.Fatal("a worker command ran without the project's approval")
	}
	result, err := executor.RunWorkerCommand(t.Context(), req)
	if err != nil || !result.OutsideSandbox || !result.Passed ||
		result.Stdout != req.TurnHome+"\n"+req.TurnTemp+"\n<worktree>\n" {
		t.Fatalf("worker command scope: %+v %v", result, err)
	}
	for _, dir := range []string{req.TurnHome, req.TurnTemp} {
		if _, err := os.Stat(filepath.Join(dir, "seen")); err != nil {
			t.Fatalf("the turn's next command would not see this one's files: %v", err)
		}
	}
	setHome(t, root)
	req.UseHomeFolder = true
	if result, err := executor.RunWorkerCommand(t.Context(), req); err != nil || !strings.HasPrefix(result.Stdout, root+"\n"+req.TurnTemp+"\n") {
		t.Fatalf("the approved home folder was not used: %+v %v", result, err)
	}
	if runtime.GOOS == "windows" {
		return // it has no folder that is for caches alone
	}
	// Of the operator's own files it can write only the caches.
	t.Setenv("HOME", filepath.Join(root, "operator"))
	caches, err := os.UserCacheDir()
	if err == nil {
		err = os.MkdirAll(caches, 0o700)
	}
	if err != nil {
		t.Fatal(err)
	}
	req.Command = "touch " + strconv.Quote(filepath.Join(caches, "x")) + " && ! touch " + strconv.Quote(filepath.Join(root, "operator", "x"))
	if result, err := executor.RunWorkerCommand(t.Context(), req); err != nil || !result.Passed {
		t.Fatalf("want writes in the cache folder and nowhere else: %+v %v", result, err)
	}
}

func TestNoisyCommandKeepsTheEndOfItsOutput(t *testing.T) {
	executor, req, _ := fixture(t)
	req.Command = "printf discard-this; printf %0307200d 0; printf retained-tail"
	result, err := executor.Run(t.Context(), req)
	if err != nil || !result.Passed || !result.OutputLimited || !strings.HasSuffix(result.Stdout, "retained-tail") ||
		strings.Contains(result.Stdout, "discard-this") {
		t.Fatalf("noisy command: passed=%t limited=%t err=%v", result.Passed, result.OutputLimited, err)
	}
}

func TestProfileClosesTheHomeFolderUnlessItIsUsed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	node, own := filepath.Join(home, ".nvm", "versions", "node", "v22", "bin"), filepath.Join(home, "bin")
	copy, codex := filepath.Join(home, "data", "copy"), filepath.Join(home, "data", "run", "codex")
	for _, dir := range []string{node, own, copy, codex, filepath.Join(home, ".ssh"), filepath.Join(home, ".nvm", "other")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{".gitconfig", "data/agentchat.sqlite3"} {
		if err := os.WriteFile(filepath.Join(home, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(home, ".vimrc")
	if err := os.Symlink(filepath.Join(home, ".gitconfig"), link); err != nil {
		t.Fatal(err)
	}
	setHome(t, home)
	t.Setenv("PATH", strings.Join([]string{node, own, "/usr/bin"}, string(os.PathListSeparator)))
	box := sandbox{reads: []string{filepath.Join(root, "sibling")}}
	if err := os.Mkdir(box.reads[0], 0o700); err != nil {
		t.Fatal(err)
	}
	profile, err := box.profile([]string{copy, "/tmp/ac-1"}, codex, false)
	if err != nil {
		t.Fatal(err)
	}
	grant := func(path, access string) string { return strconv.Quote(path) + " = " + strconv.Quote(access) + "\n" }
	for _, line := range []string{
		`":root" = "read"` + "\n", `":slash_tmp" = "read"` + "\n",
		grant(filepath.Join(home, ".ssh"), "deny"), grant(filepath.Join(home, ".gitconfig"), "deny"),
		grant(filepath.Join(home, ".nvm", "other"), "deny"), grant(filepath.Join(home, "data", "agentchat.sqlite3"), "deny"),
		grant(filepath.Dir(node), "read"), grant(own, "read"), grant(box.reads[0], "read"),
		grant(copy, "write"), grant("/tmp/ac-1", "write"), grant(codex, "deny"), "enabled = true\n",
	} {
		if !strings.Contains(string(profile), line) {
			t.Errorf("profile is missing %s", line)
		}
	}
	// On the way to a granted folder, and a link, whose file is closed itself.
	for _, open := range []string{home, filepath.Join(home, ".nvm"), filepath.Join(home, "data"), link} {
		if strings.Contains(string(profile), strconv.Quote(open)+" =") {
			t.Errorf("profile has a rule for %s", open)
		}
	}
	profile, err = box.profile([]string{copy}, codex, true)
	if err != nil || strings.Contains(string(profile), grant(filepath.Join(home, ".ssh"), "deny")) {
		t.Fatalf("profile with the home folder on: %s %v", profile, err)
	}
}
