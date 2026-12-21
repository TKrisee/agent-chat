package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestWorkerProofCapturesExactTreeAndIntegrationDoesNotRerunCheck(t *testing.T) {
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Delivery = nil
	state.Plan.Parts = state.Plan.Parts[:1]
	part := state.Plan.Parts[0]
	part.Check = checkSpec{Command: `test "$(cat result.txt)" = expected && mkdir -p ignored/cache`, Timeout: 10}
	state.Plan.Parts[0] = part
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	git := e.cfg.Workspaces
	tree, err := git.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	state.Attempts = map[string]workspace.Worktree{part.ID: tree}
	state.Completed = map[string]partReceipt{}
	for name, content := range map[string]string{"result.txt": "expected\n", ".gitignore": "ignored/cache/\n"} {
		if err := os.WriteFile(filepath.Join(tree.Path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := &workerCheckProof{workspace: git, worktree: tree, expected: func(cmd string) bool { return cmd == part.Check.Command }}
	p.reset()
	run := func(id, text string) {
		t.Helper()
		p.observe(ctx, runner.Event{Kind: runner.EventCommand, ItemID: id, Command: &runner.CommandObservation{Phase: "started", Command: text, CWD: tree.Path}})
		command := exec.CommandContext(ctx, "/bin/sh", "-c", text)
		command.Dir = tree.Path
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture command failed: %v: %s", err, output)
		}
		exit := command.ProcessState.ExitCode()
		p.observe(ctx, runner.Event{Kind: runner.EventCommand, ItemID: id, Command: &runner.CommandObservation{Phase: "completed", Command: text, CWD: tree.Path, ExitCode: &exit}})
	}

	run("first-test", part.Check.Command)
	run("later-read", "cat result.txt")
	if _, checked := p.result(ctx, part.Check); !checked.Passed {
		t.Fatal("an unchanged harmless command erased worker proof")
	}
	run("later-write", "printf 'different' > result.txt")
	if _, checked := p.result(ctx, part.Check); checked.Passed {
		t.Fatal("accepted a check before a later write")
	}
	run("restore", "printf 'expected\\n' > result.txt")
	run("latest-test", part.Check.Command)
	proofTree, checked := p.result(ctx, part.Check)
	if !checked.Passed || proofTree == "" {
		t.Fatal("missing observed proof on exact final tree")
	}
	paths, err := git.ChangedPaths(ctx, tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "result.txt"), []byte("different after proof"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git.CaptureCheckedTree(ctx, tree, paths, "Stale proof", proofTree); err == nil {
		t.Fatal("captured work that changed after the observed proof")
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "result.txt"), []byte("expected\n"), 0600); err != nil {
		t.Fatal(err)
	}
	commit, err := git.CaptureCheckedTree(ctx, tree, paths, "Checked worker output", proofTree)
	if err != nil {
		t.Fatal(err)
	}
	checked.TreeID = commit
	e.cfg.Checks = retainedCheckFixture{run: func(checks.Request) (checks.Result, error) {
		t.Fatal("the app reran the worker's part during integration")
		return checks.Result{}, nil
	}}
	if err := e.combine(ctx, state, partResult{part: part, tree: tree, commit: commit, check: checked, attempt: 1, observedProof: true}, ""); err != nil {
		t.Fatal(err)
	}
	stored := state.Completed[part.ID]
	integrated, err := git.CommitTree(ctx, state.Repository, stored.Integration.Commit)
	if err != nil || integrated != proofTree || stored.Check.TreeID != commit {
		t.Fatalf("integration did not preserve the checked commit's tree: %q %+v %v", integrated, stored.Check, err)
	}
	if _, err := os.Stat(tree.Path); !os.IsNotExist(err) {
		t.Fatalf("settled checkout with an empty ignored tool directory should be removed: %v", err)
	}
}

func TestWorkerPromptGivesOneRunnableCheckForProvider(t *testing.T) {
	part := partSpec{ID: "p-stock", Title: "Warehouse totals", Goal: "Preserve the expected totals",
		Requirements: []string{"r-totals"}, Check: checkSpec{Command: "go test -count=1 ./...", Timeout: 30}}
	cwd := "/private/tmp/Space in worker path"
	for _, provider := range []string{"codex", "claude"} {
		invocation := part.Check.Command
		if provider == "claude" {
			invocation = "/bin/sh /private/tmp/agentchat-approved-check-fixture/check.sh"
		}
		input := workerPartInput("project-packet", cwd, part) + "\n" + workerCheckInstruction(provider, invocation, part.Check)
		if strings.Count(input, invocation) != 1 || !strings.HasSuffix(input, "\n"+invocation) ||
			(provider == "claude" && strings.Contains(input, part.Check.Command)) ||
			!strings.Contains(input, part.Goal) || !strings.Contains(input, part.Requirements[0]) {
			t.Fatalf("%s prompt supplies conflicting or missing check instructions: %q", provider, input)
		}
	}
}
