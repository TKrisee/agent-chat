package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// checkedMilestone attaches an operator folder with readme.txt and
// milestone.txt and prepares a checked milestone that writes file.
func checkedMilestone(t *testing.T, file string) (*Manager, Project, Delivery) {
	t.Helper()
	m, root := testManager(t)
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{"readme.txt": "operator\n", "milestone.txt": "before\n"})
	p := attach(t, m, folder)
	return m, p, prepareDelivery(t, m, p, p.InitialTip, integratePart(t, m, p, gittest.Files{file: "checked\n"}))
}

func TestPlainDeliveryKeepsUnrelatedChangesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	m, p, d := checkedMilestone(t, "milestone.txt")
	ctx := t.Context()
	gittest.Write(t, p.Folder, "readme.txt", "operator edit\n")
	gittest.Write(t, p.Folder, "notes.txt", "untracked\n")
	if err := m.CheckDelivery(ctx, p, d); err != nil {
		t.Fatalf("unrelated changes stopped delivery: %v", err)
	}
	for range 2 {
		deliver(t, m, p, d)
	}
	expectFile(t, p.Folder, "milestone.txt", "checked\n")
	expectFile(t, p.Folder, "readme.txt", "operator edit\n")
	expectFile(t, p.Folder, "notes.txt", "untracked\n")
	if err := m.CheckDelivery(ctx, p, d); err != nil {
		t.Fatalf("a delivered milestone is checked again: %v", err)
	}
}

// Git refuses to overwrite a file the operator changed: the refusal names it,
// the file stays, and the delivery can be tried again once it is out of the
// way. The dry run doesn't see an ignored file; the delivery itself does.
func TestDeliveryNamesTheOperatorsFilesInItsWay(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, file, ignored string }{
		{name: "edited", file: "milestone.txt"},
		{name: "untracked", file: "new.txt"},
		{name: "ignored", file: "build/config.json", ignored: "build/\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			m, p, d := checkedMilestone(t, test.file)
			ctx := t.Context()
			if test.ignored != "" {
				gittest.Write(t, p.Folder, ".gitignore", test.ignored)
			}
			gittest.Write(t, p.Folder, "readme.txt", "operator edit\n")
			gittest.Write(t, p.Folder, test.file, "operator's own\n")
			var refused *DeliveryRefusedError
			if err := m.CheckDelivery(ctx, p, d); test.ignored == "" && (!errors.As(err, &refused) || !slices.Equal(refused.Paths, []string{test.file})) {
				t.Fatalf("dry run: %v", err)
			}
			if err := m.Deliver(ctx, p, d); !errors.As(err, &refused) || !slices.Equal(refused.Paths, []string{test.file}) {
				t.Fatalf("delivery: %v", err)
			}
			if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Ready {
				t.Fatalf("refused delivery state = %q, %v", state, err)
			}
			expectFile(t, p.Folder, test.file, "operator's own\n")
			if err := os.Remove(filepath.Join(p.Folder, test.file)); err != nil {
				t.Fatal(err)
			}
			if test.file == "milestone.txt" {
				gittest.Git(t, p.Folder, "checkout", "--", test.file)
			}
			deliver(t, m, p, d)
			expectFile(t, p.Folder, test.file, "checked\n")
			expectFile(t, p.Folder, "readme.txt", "operator edit\n")
		})
	}
}

// The customer looks at an older version while the milestone is checked: its
// branch stays where it is.
func TestDeliveryCheckLeavesAnotherOpenBranchAlone(t *testing.T) {
	t.Parallel()
	m, p, d := checkedMilestone(t, "milestone.txt")
	gittest.Git(t, p.Folder, "checkout", "-q", "-b", "older")
	if err := m.CheckDelivery(t.Context(), p, d); !errors.Is(err, ErrPending) {
		t.Fatalf("the check went on with another branch open: %v", err)
	}
	expectFile(t, p.Folder, "milestone.txt", "before\n")
}

func TestPlainDeliveryReportsMovedTarget(t *testing.T) {
	t.Parallel()
	m, p, d := checkedMilestone(t, "milestone.txt")
	ctx := t.Context()
	gittest.Write(t, p.Folder, "readme.txt", "operator moved on\n")
	gittest.Git(t, p.Folder, "commit", "-am", "Operator commit")
	if state, err := m.DeliveryState(ctx, p, d); err != nil || state != Moved {
		t.Fatalf("moved target: %q %v", state, err)
	}
	if err := m.Deliver(ctx, p, d); !errors.Is(err, ErrStale) {
		t.Fatalf("delivery onto a moved branch: %v", err)
	}
	tip, err := m.TargetTip(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	again := catchUp(t, m, p, d)
	if again.Parent != tip {
		t.Fatalf("re-apply onto the new tip: %+v", again)
	}
	deliver(t, m, p, again)
	expectFile(t, p.Folder, "readme.txt", "operator moved on\n")
	expectFile(t, p.Folder, "milestone.txt", "checked\n")
}

// An ignored build folder doesn't stop a delivery that adds a file to it.
func TestDeliveryIntoAnIgnoredFolderLetsGitDecide(t *testing.T) {
	t.Parallel()
	m, p, d := checkedMilestone(t, "build/config.json")
	gittest.Write(t, p.Folder, ".gitignore", "build/\n")
	gittest.Write(t, p.Folder, "build/out.o", "editor output\n")
	deliver(t, m, p, d)
	expectFile(t, p.Folder, "build/config.json", "checked\n")
	expectFile(t, p.Folder, "build/out.o", "editor output\n")
}

// A file the operator only touched, or saved again with the same contents, is
// not a change of theirs.
func TestATouchedFileDoesntStopADelivery(t *testing.T) {
	t.Parallel()
	m, p, d := checkedMilestone(t, "milestone.txt")
	path := filepath.Join(p.Folder, "milestone.txt")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	deliver(t, m, p, d)
	expectFile(t, p.Folder, "milestone.txt", "checked\n")
}
