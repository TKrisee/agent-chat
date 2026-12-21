package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestCompositeDependentWorkerIntegration(t *testing.T) {
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := e.cfg.Workspaces
	state.Delivery = nil
	state.Completed = make(map[string]partReceipt)
	state.Attempts = make(map[string]workspace.Worktree)
	sibling, err := git.Create(ctx, filepath.Join(filepath.Dir(state.Repository.Folder), "library"))
	if err != nil {
		t.Fatal(err)
	}
	mainBase, err := git.InternalTip(ctx, state.Repository)
	if err != nil {
		t.Fatal(err)
	}
	state.Members = []memberState{
		{ID: "main", Name: "project", Repository: state.Repository, Anchor: mainBase},
		{ID: "library", Name: "library", Repository: sibling, Anchor: sibling.InitialTip},
	}
	producer, consumer := state.Plan.Parts[0], state.Plan.Parts[1]
	producer.Folder, consumer.Folder = "library", "project"
	consumer.Dependencies = []string{producer.ID}
	producer.Check.Command = "test -s produced.txt"
	consumer.Check.Command = "cmp consumed.txt ../library/produced.txt"
	state.Plan.Parts = []partSpec{producer, consumer}
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	for i, part := range []partSpec{producer, consumer} {
		ready := readyParts(state.Plan, state.Completed)
		if len(ready) != 1 || ready[0].ID != part.ID {
			t.Fatalf("dependency ordering was not preserved: %+v", ready)
		}
		tree, err := e.preparePartAttempt(ctx, state, part)
		if err != nil {
			t.Fatal(err)
		}
		roots, err := e.partSiblingRoots(ctx, state, part.ID, tree)
		if err != nil || len(roots) != 1 {
			t.Fatalf("wrong sibling scope %v: %v", roots, err)
		}
		name, content := "produced.txt", []byte("integrated dependency\n")
		if i == 1 {
			name = "consumed.txt"
			content, err = os.ReadFile(filepath.Join(roots[0], "produced.txt"))
			if err != nil || string(content) != "integrated dependency\n" {
				t.Fatalf("consumer missed the integrated sibling: %s %v", content, err)
			}
		}
		if err := os.WriteFile(filepath.Join(tree.Path, name), content, 0600); err != nil {
			t.Fatal(err)
		}
		proof := &workerCheckProof{workspace: git, worktree: tree, expected: func(cmd string) bool { return cmd == part.Check.Command }}
		proof.reset()
		observation := runner.CommandObservation{Phase: "started", Command: part.Check.Command, CWD: tree.Path}
		proof.observe(ctx, runner.Event{Kind: runner.EventCommand, ItemID: "check", Command: &observation})
		command := exec.CommandContext(ctx, "/bin/sh", "-c", part.Check.Command)
		command.Dir = tree.Path
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("fixture part check failed: %v %s", err, out)
		}
		exitCode := command.ProcessState.ExitCode()
		observation.Phase, observation.ExitCode = "completed", &exitCode
		proof.observe(ctx, runner.Event{Kind: runner.EventCommand, ItemID: "check", Command: &observation})
		snapshot, checked := proof.result(ctx, part.Check)
		if !checked.Passed {
			t.Fatal("worker proof failed")
		}
		head, err := git.CaptureCheckedTree(ctx, tree, []string{name}, part.Title, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		checked.TreeID = head
		if err := e.combine(ctx, state, partResult{part: part, tree: tree, commit: head, check: checked, observedProof: true}, ""); err != nil {
			t.Fatal(err)
		}
		receipt := state.Completed[part.ID]
		if len(receipt.Inputs) != 2 || receipt.Integration.Worktree.Project != tree.Project {
			t.Fatalf("receipt did not capture member and frozen inputs: %+v", receipt)
		}
		if _, err := os.Stat(tree.Composite); !os.IsNotExist(err) {
			t.Fatal("settled composite was not cleaned")
		}
	}
	main := state.Completed[consumer.ID].Integration.Worktree.Project
	if main != state.Repository || state.Completed[producer.ID].Integration.Worktree.Project != sibling {
		t.Fatal("a part integrated into the wrong member")
	}
}
