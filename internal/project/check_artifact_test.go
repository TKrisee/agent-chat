package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
)

func TestExactCheckWithBuildOutput(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	tree, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{
		"go.mod":  "module example.com/fixture\n\ngo 1.22\n",
		"main.go": "package main\nfunc main(){println(\"ready\")}\n",
	} {
		if err := os.WriteFile(filepath.Join(tree.Path, name), []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tree.Path, ".gitignore"), []byte("cache/\nnode_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	commit, err := git.Capture(ctx, tree, []string{"go.mod", "main.go", ".gitignore"}, "Small Go application")
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	external := filepath.Join(outside, "keep")
	if err := os.WriteFile(external, []byte("external content"), 0600); err != nil {
		t.Fatal(err)
	}
	var checkTree string
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		checkTree = req.Worktree
		command := exec.CommandContext(ctx, "/bin/sh", "-ec", req.Command)
		command.Dir = req.Worktree
		command.Env = append(os.Environ(), "GOPROXY=off", "GOTOOLCHAIN=local", "GOWORK=off", "AGENTCHAT_TEST_EXTERNAL="+external, "AGENTCHAT_TEST_EXTERNAL_DIR="+outside)
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("check command failed: %v: %s", err, out)
		}
		status := 0
		return checks.Result{TreeID: req.TreeID, Command: req.Command, Passed: true, ExitCode: &status}, nil
	}}
	spec := checkSpec{Command: `go build -o tiny . && [ "$(./tiny 2>&1)" = ready ]`, Timeout: 45}
	result, err := engine.checkExact(ctx, state, commit, spec, nil)
	if err != nil || !result.Passed {
		t.Fatalf("checked %s (passed %t): %v", result.TreeID, result.Passed, err)
	}
	if _, err := os.Stat(checkTree); !os.IsNotExist(err) {
		t.Fatalf("successful check tree still exists: %v", err)
	}
	if _, err := exec.LookPath("node"); err == nil {
		node := checkSpec{Command: `mkdir -p dist cache/nested node_modules/.bin node_modules/pkg &&
node -e 'const fs = require("node:fs");
fs.writeFileSync("dist/index.js", "console.log(42)");
fs.writeFileSync("cache/nested/catalog", "cache");
fs.writeFileSync("node_modules/pkg/x", "console.log(43)");
fs.symlinkSync("../pkg/x", "node_modules/.bin/x");
fs.symlinkSync(process.env.AGENTCHAT_TEST_EXTERNAL_DIR, "cache/outside");
fs.linkSync(process.env.AGENTCHAT_TEST_EXTERNAL, "cache/nested/shared");' &&
[ "$(node dist/index.js)" = 42 ] && [ "$(node node_modules/.bin/x)" = 43 ]`, Timeout: 45}
		result, err := engine.checkExact(ctx, state, commit, node, nil)
		if err != nil || !result.Passed {
			t.Fatalf("Node behavior check with dist/ output: %+v %v", result, err)
		}
		if _, err := os.Stat(checkTree); !os.IsNotExist(err) {
			t.Fatalf("successful Node check tree still exists: %v", err)
		}
		if content, err := os.ReadFile(external); err != nil || string(content) != "external content" {
			t.Fatalf("a link target outside the check tree was changed: %q, %v", content, err)
		}
	} else {
		t.Log("Node unavailable; skipping generated JavaScript check")
	}

	authorOutput := filepath.Join(tree.Path, "output.txt")
	if err := os.WriteFile(authorOutput, []byte("author output"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := git.RemoveSettled(ctx, settled(tree, commit)); err == nil {
		t.Fatal("strict author cleanup removed an untracked file")
	}
	if _, err := os.Stat(authorOutput); err != nil {
		t.Fatalf("author output was lost: %v", err)
	}
	for _, test := range []struct {
		name, extra, preserved string
	}{
		{"tracked edit", "printf '// changed\n' >> main.go", "main.go"},
		{"staged file", "printf 'staged\n' > staged.txt && git add -- staged.txt", "staged.txt"},
		{"untracked FIFO", "mkfifo output.fifo", "output.fifo"},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := checkSpec{Command: spec.Command + " && " + test.extra, Timeout: spec.Timeout}
			result, err := engine.checkExact(ctx, state, commit, spec, nil)
			if !result.Passed || err == nil || !strings.Contains(err.Error(), "dirty scratch worktree") {
				t.Fatalf("expected the unexpected change to prevent cleanup: %+v %v", result, err)
			}
			for _, name := range []string{"tiny", test.preserved} {
				if _, err := os.Lstat(filepath.Join(checkTree, name)); err != nil {
					t.Fatalf("dirty check tree did not preserve %s: %v", name, err)
				}
			}
			if test.name == "untracked FIFO" {
				// The first cleanup stopped after journaling. Once the unrelated
				// file is resolved, startup can remove the build output.
				if err := os.Remove(filepath.Join(checkTree, test.preserved)); err != nil {
					t.Fatal(err)
				}
				if err := engine.reconcileCleanup(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(checkTree); !os.IsNotExist(err) {
					t.Fatalf("journal replay left the check tree: %v", err)
				}
			}
		})
	}
}
