package workspace

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// deliveredM1 delivers milestone.txt as M1 and integrates M2's second.txt
// on top of the internal branch.
func deliveredM1(t *testing.T) (*Manager, Project, Delivery, string) {
	t.Helper()
	m, p, d := checkedMilestone(t, "milestone.txt")
	deliver(t, m, p, d)
	return m, p, d, integratePart(t, m, p, gittest.Files{"second.txt": "m2\n"})
}

// The operator reset their branch to before M1 and committed. M2 goes onto
// their branch as it is: M1 stays gone, and the app's private tip stays on its
// own commits.
func TestDeliveryAfterAnOperatorResetAddsOnlyItsOwnChanges(t *testing.T) {
	t.Parallel()
	m, p, m1, m2 := deliveredM1(t)
	ctx := t.Context()
	d := prepareDelivery(t, m, p, m1.Tip, m2)
	gittest.Git(t, p.Folder, "reset", "--hard", "--quiet", p.InitialTip)
	gittest.Commit(t, p.Folder, gittest.Files{"operator.txt": "operator\n"})
	if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Moved {
		t.Fatalf("reset branch is not a moved target: %q %v", state, err)
	}
	d = catchUp(t, m, p, d)
	if tip, err := m.InternalTip(ctx, p); err != nil || tip != m2 {
		t.Fatalf("re-apply moved the integration ref: %s %v", tip, err)
	}
	deliver(t, m, p, d)
	expectFile(t, p.Folder, "milestone.txt", "before\n")
	expectFile(t, p.Folder, "second.txt", "m2\n")
	expectFile(t, p.Folder, "operator.txt", "operator\n")
}

// When the operator commits on the parent's or a submodule's branch after
// the check, CatchUp puts the milestone onto the new tip with the right submodule pointer. An app interrupted while adopting it
// runs the same steps again on restart: they see the finished state.
func TestSubmoduleDeliveryReappliesOntoAMovedBranch(t *testing.T) {
	t.Parallel()
	for _, moved := range []string{"parent", "submodule"} {
		t.Run(moved, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			m, p, _ := submoduleProject(t, "art")
			child := filepath.Join(p.Folder, "art")
			part := integratePart(t, m, p, gittest.Files{"art/new.txt": "milestone\n"}, "art")
			stale := prepareDelivery(t, m, p, p.InitialTip, part)
			folder := p.Folder
			if moved == "submodule" {
				folder = child
			}
			operator := gittest.Commit(t, folder, gittest.Files{"operator.txt": "operator\n"})
			if state, err := m.DeliveryState(ctx, p, stale); err != nil || state != Moved {
				t.Fatalf("moved branch: %q %v", state, err)
			}
			d := catchUp(t, m, p, stale)
			deliver(t, m, p, d)
			expectFile(t, folder, "operator.txt", "operator\n")
			expectFile(t, child, "new.txt", "milestone\n")
			if gittest.Git(t, folder, "rev-parse", "HEAD^") != operator {
				t.Fatal("the milestone is not on the operator's commit")
			}
			head := gittest.Git(t, child, "rev-parse", "HEAD")
			if gittest.Git(t, p.Folder, "rev-parse", "HEAD:art") != head {
				t.Fatal("parent pointer does not name the delivered submodule commit")
			}
			for round := 1; round <= 2; round++ {
				if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Delivered {
					t.Fatalf("round %d state: %q %v", round, state, err)
				}
				if base, err := m.AdoptDelivery(ctx, p, d); err != nil || base != d.Candidate {
					t.Fatalf("round %d adopt: %s %v", round, base, err)
				}
				if tip, err := m.InternalTip(ctx, p); err != nil || tip != d.Candidate {
					t.Fatalf("round %d: private ref %s is not the delivered commit (%v)", round, tip, err)
				}
				if pin := gittest.Git(t, child, "for-each-ref", "--format=%(objectname)", "refs/agentchat/submodules/"); pin != head {
					t.Fatalf("round %d: the child pin %q is not the delivered commit", round, pin)
				}
			}
			if gittest.Git(t, child, "rev-parse", "HEAD") != head || gittest.Git(t, p.Folder, "rev-parse", "HEAD") != d.Candidate {
				t.Fatal("a re-run changed the delivered branches")
			}
		})
	}
}

func TestReapplyConflictNamesTheFilesAndTheMovedTip(t *testing.T) {
	t.Parallel()
	m, p, m1, m2 := deliveredM1(t)
	gittest.Git(t, p.Folder, "reset", "--hard", "--quiet", p.InitialTip)
	moved := gittest.Commit(t, p.Folder, gittest.Files{"second.txt": "operator\n"})
	_, err := m.CatchUp(t.Context(), p, prepareDelivery(t, m, p, m1.Tip, m2), "M2")
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Onto != moved || !slices.Contains(conflict.Paths, "second.txt") {
		t.Fatalf("re-apply conflict: %v", err)
	}
	expectFile(t, p.Folder, "second.txt", "operator\n")
}

// A submodule's local branch is often behind the commit the project records,
// which the workers built on. It only moves forward, with nothing to catch up.
func TestASubmoduleBranchBehindItsProjectJustMovesForward(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	parent := filepath.Join(root, "parent")
	gittest.SubmoduleParent(t, parent, "art")
	child := filepath.Join(parent, "art")
	old := gittest.Git(t, child, "rev-parse", "HEAD")
	gittest.Commit(t, child, gittest.Files{"recorded.txt": "recorded\n"})
	gittest.Git(t, parent, "commit", "--quiet", "-am", "Record art")
	gittest.Git(t, child, "reset", "--quiet", "--hard", old)
	p := attach(t, m, parent)
	d := prepareDelivery(t, m, p, p.InitialTip, integratePart(t, m, p, gittest.Files{"art/new.txt": "milestone\n"}, "art"))
	deliver(t, m, p, d)
	expectFile(t, child, "recorded.txt", "recorded\n")
	expectFile(t, child, "new.txt", "milestone\n")
}
