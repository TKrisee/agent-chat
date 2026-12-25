package workspace

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func advanceBareFixture(t *testing.T, bare, ref, file string) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "remote-edit")
	gittest.Git(t, bare, "worktree", "add", "--quiet", "--detach", work, ref)
	tip := gittest.Commit(t, work, gittest.Files{file: "upstream edit\n"})
	gittest.Git(t, bare, "update-ref", ref, tip)
	return tip
}

func TestMilestoneFollowUpContinuesThePriorBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t)
	first := prepareMilestone(t, m, p, nil, "lead/fix")
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	prior := first.Branches[0]
	unchanged, err := m.PrepareMilestoneMerge(ctx, p, prior)
	if err != nil || unchanged.Commit != prior.Candidate || unchanged.Worktree.Path != "" {
		t.Fatalf("unnecessary merge: %+v %v", unchanged, err)
	}
	prior.Merge = unchanged.Commit
	next := prepareMilestone(t, m, p, []MilestoneBranch{prior}, prior.Name)
	b := next.Branches[0]
	if b.Previous != prior.Candidate || b.Name != prior.Name || b.Parent != prior.Candidate {
		t.Fatal("follow-up does not continue the prior branch")
	}
	if err := m.PushMilestone(ctx, p, &next); err != nil {
		t.Fatal(err)
	}
	if gittest.Git(t, remotes[""], "rev-parse", prior.Name) != next.Candidate || gittest.Git(t, p.Folder, "rev-parse", "HEAD") != p.InitialTip {
		t.Fatal("wrong follow-up ref")
	}
	// The operator's Git has the branch open in another folder.
	other := filepath.Join(t.TempDir(), "checked-out")
	gittest.Git(t, p.Folder, "worktree", "add", other, prior.Name)
	third := next
	third.Branches = []MilestoneBranch{next.Branches[0]}
	third.Candidate = gittest.Git(t, p.Folder, "commit-tree", next.Candidate+"^{tree}", "-p", next.Candidate, "-m", "Follow-up")
	third.Branches[0].Previous, third.Branches[0].Candidate = next.Candidate, third.Candidate
	if err := m.Deliver(ctx, p, third); err == nil || gittest.Git(t, other, "rev-parse", "HEAD") != next.Candidate {
		t.Fatalf("moved a branch checked out elsewhere: %v", err)
	}
}

func TestMilestoneFollowUpRejectsConcurrentRemoteEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t)
	first := prepareMilestone(t, m, p, nil, "lead/fix")
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	prior := first.Branches[0]
	prior.Merge = prior.Candidate
	next := prepareMilestone(t, m, p, []MilestoneBranch{prior}, prior.Name)
	external := advanceBareFixture(t, remotes[""], "refs/heads/"+prior.Name, "other.txt")
	err := m.PushMilestone(ctx, p, &next)
	if err == nil || next.Branches[0].Pushed || gittest.Git(t, remotes[""], "rev-parse", prior.Name) != external {
		t.Fatal("plain push did not refuse the concurrent edit")
	}
	for _, failure := range []error{err, errRemoteRead} {
		message := failure.Error()
		if !strings.Contains(message, "SSH agent") || !strings.Contains(message, "Git credential helper") || strings.Contains(message, remotes[""]) {
			t.Fatal("Git failure must include safe access guidance without the destination")
		}
	}
}

// A follow-up merges each pull request's moved base into its branch first,
// in the project and in the submodule, and the project's base records the
// submodule's merged branch; a submodule the pull request didn't change gets
// a branch of its own.
func TestMilestoneFollowUpMergesBaseAndChild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, p, remotes := milestoneFixture(t, "art", "audio")
	first := prepareMilestone(t, m, p, nil, "lead/fix", "art")
	if err := m.PushMilestone(ctx, p, &first); err != nil {
		t.Fatal(err)
	}
	prior := first.Branches
	heads := map[string]string{}
	for i, b := range prior {
		file := "milestone.txt"
		if b.Path != "" {
			file = "upstream.txt"
		}
		heads[b.Path] = advanceBareFixture(t, remotes[b.Path], "refs/heads/main", file)
		merge, err := m.PrepareMilestoneMerge(ctx, p, prior[i])
		if b.Path == "" {
			if !errors.Is(err, ErrConflict) || len(merge.Conflicts) != 1 || merge.Conflicts[0] != file {
				t.Fatalf("expected isolated merge conflict: %+v %v", merge, err)
			}
			gittest.Write(t, merge.Worktree.Path, file, "resolved\n")
			merge, err = m.Resolve(ctx, merge, "Resolve reviewed conflict")
		}
		if err != nil {
			t.Fatal(err)
		}
		prior[i].Merge = merge.Commit
		repo, _ := milestoneRepository(p, b)
		if got := gittest.Git(t, repo.Folder, "rev-list", "--parents", "-1", merge.Commit); got != merge.Commit+" "+b.Candidate+" "+heads[b.Path] {
			t.Fatal("unverified merge ancestry")
		}
	}
	next := prepareMilestone(t, m, p, prior, "lead/fix", "art", "audio")
	expectIn(t, filepath.Join(p.Folder, "art"), next.Children[0].Candidate, "upstream.txt", "upstream edit")
	if err := m.PushMilestone(ctx, p, &next); err != nil {
		t.Fatal(err)
	}
	if len(next.Branches) != 3 {
		t.Fatal("missing updated or fresh child branch")
	}
	for _, b := range next.Branches {
		if !b.Pushed || gittest.Git(t, remotes[b.Path], "rev-parse", b.Name) != b.Candidate {
			t.Fatal("wrong merge published")
		}
		if b.Path == "audio" {
			if b.Previous != "" || !strings.HasPrefix(b.Name, "lead/fix-") {
				t.Fatal("fresh child reused existing branch")
			}
			continue
		}
		i := 0
		if b.Path == "" {
			i = 1
		}
		if b.Name != prior[i].Name || b.Previous != prior[i].Candidate {
			t.Fatalf("incorrect update ancestry: %+v", b)
		}
		// The submodule's work starts on its merged branch; the project's
		// base is its merge with the submodule's merged branch recorded.
		if b.Path == "art" && b.Parent != prior[i].Merge || !m.isAncestor(ctx, filepath.Join(p.Folder, b.Path), prior[i].Merge, b.Candidate) {
			t.Fatalf("%q: the follow-up does not build on the merged branch", b.Path)
		}
		if gittest.Git(t, remotes[b.Path], "rev-parse", "main") != heads[b.Path] {
			t.Fatal("operator base changed")
		}
	}
}
