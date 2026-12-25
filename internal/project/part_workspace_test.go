package project

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// A part in one folder reads the project's other folders beside its own, at
// their combined tips, so a consumer sees what its producer in another folder
// made. A finished part's folders go, except those of a part nothing else
// depends on: its check may run there again right before the delivery.
func TestSiblingFoldersCarryDependentWork(t *testing.T) {
	t.Parallel()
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
		roots := siblingRoots(tree)
		if len(roots) != 1 || len(tree.Siblings) != 1 || roots[0] == tree.Path {
			t.Fatalf("wrong sibling scope %v", roots)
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
		exitCode := 0
		checked := checks.Result{Command: part.Check.Command, ExitCode: &exitCode, Passed: true}
		head, err := git.Commit(ctx, tree, part.Title)
		if err != nil {
			t.Fatal(err)
		}
		checked.TreeID = head
		if err := e.combine(ctx, state, partResult{part: part, tree: tree, commit: head, check: checked}, ""); err != nil {
			t.Fatal(err)
		}
		receipt := state.Completed[part.ID]
		if !receipt.Integration.Worktree.Project.Equal(tree.Project) {
			t.Fatalf("receipt names the wrong folder: %+v", receipt)
		}
		if i == 1 { // the first one's folder goes without a clean-up
			if err := e.flushCleanup(ctx, state); err != nil {
				t.Fatal(err)
			}
		}
		for _, copy := range append([]string{tree.Path}, roots...) {
			if _, err := os.Stat(copy); os.IsNotExist(err) != (i == 0) {
				t.Fatalf("part %s's folder %s after it finished: %v", part.ID, copy, err)
			}
		}
	}
	main := state.Completed[consumer.ID].Integration.Worktree.Project
	if !main.Equal(state.Repository) || !state.Completed[producer.ID].Integration.Worktree.Project.Equal(sibling) {
		t.Fatal("a part integrated into the wrong member")
	}
}
