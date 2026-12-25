package workspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func TestSubmoduleParallelProofAndPartialDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, pins := submoduleProject(t, "art", "audio")
	parent := p.Folder
	a, b := prepare(t, m, p, "", "art", "audio"), prepare(t, m, p, "", "art")
	gittest.Write(t, a.Path, "readme.txt", "parent\n")
	gittest.Write(t, a.Path, "art/new.txt", "first\n")
	gittest.Write(t, a.Path, "audio/asset.txt", "second\n")
	gittest.Write(t, b.Path, "art/other.txt", "parallel\n")
	one := capture(t, m, a, "art/new.txt", "audio/asset.txt", "readme.txt")
	two := capture(t, m, b, "art/other.txt")
	first := integrate(t, m, p, one)
	second := integrate(t, m, p, two)
	if err := m.Advance(ctx, p, first.Commit, second.Commit); err != nil {
		t.Fatal(err)
	}
	clean(t, m, p)
	d := prepareDelivery(t, m, p, p.InitialTip, second.Commit)
	if !slices.Equal(d.ChangedSubmodules(), []string{"art", "audio"}) {
		t.Fatal("missing child delivery targets")
	}
	files, err := m.ChangedFiles(ctx, p, d.Anchor, d.Tip)
	if err != nil || !slices.Contains(files, "audio/asset.txt") || !slices.Contains(files, "art/other.txt") {
		t.Fatalf("delivery files: %v %v", files, err)
	}
	record, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var saved Delivery
	if err := json.Unmarshal(record, &saved); err != nil {
		t.Fatal(err)
	}
	firstChild := filepath.Join(parent, "art")
	secondChild := filepath.Join(parent, "audio")
	// Every child must pass preflight before the first branch can move.
	gittest.Write(t, secondChild, "asset.txt", "operator\n")
	var refused *DeliveryRefusedError
	if err := m.CheckDelivery(ctx, p, saved); !errors.As(err, &refused) || !slices.Equal(refused.Paths, []string{"audio/asset.txt"}) {
		t.Fatalf("overlapping child: %v", err)
	}
	if gittest.Git(t, firstChild, "rev-parse", "HEAD") != pins["art"] {
		t.Fatal("first child advanced despite an overlapping sibling")
	}
	gittest.Git(t, secondChild, "checkout", "--", "asset.txt")
	// Simulate a process exit after one child FF but before receipt storage.
	gittest.Git(t, firstChild, "merge", "--ff-only", saved.Children[0].Candidate)
	if state, err := m.DeliveryState(ctx, p, saved); err != nil || state != Ready {
		t.Fatalf("partial: %q %v", state, err)
	}
	// A parent file the delivery doesn't touch doesn't hold it.
	gittest.Write(t, parent, "operator.txt", "pending\n")
	for range 2 {
		deliver(t, m, p, saved)
	}
	expectFile(t, parent, "operator.txt", "pending\n")
	if err := os.Remove(filepath.Join(parent, "operator.txt")); err != nil {
		t.Fatal(err)
	}
	for _, child := range saved.Children {
		if gittest.Git(t, child.Repository.Folder, "rev-parse", "HEAD") != child.Candidate || gittest.Git(t, parent, "rev-parse", "HEAD:"+child.Path) != child.Candidate {
			t.Fatal("wrong child pointer")
		}
	}
	expectFile(t, parent, "readme.txt", "parent\n")
	expectFile(t, parent, "art/new.txt", "first\n")
	expectFile(t, parent, "art/other.txt", "parallel\n")
	expectFile(t, parent, "audio/asset.txt", "second\n")
	if got := gittest.Git(t, parent, "status", "--porcelain=v1"); got != "" {
		t.Fatalf("dirty publication: %s", got)
	}
}
