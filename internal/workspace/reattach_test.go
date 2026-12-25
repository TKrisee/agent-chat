package workspace

import (
	"path/filepath"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

// Each attachment has its own integration branch, slop-machine/<id>, so adding a
// folder again starts from its current branch and leaves the earlier
// project's branch and work alone.
func TestAttachingAgainKeepsTheEarlierProjectsBranch(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	ctx := t.Context()
	folder := filepath.Join(root, "repo")
	archived, err := m.Create(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	oldWorker := prepare(t, m, archived, "")
	gittest.Write(t, oldWorker.Path, "unpublished.txt", "archived work\n")
	oldIntegration := integrate(t, m, archived, capture(t, m, oldWorker, "unpublished.txt"))

	target := gittest.Commit(t, folder, gittest.Files{"operator.txt": "current checkout\n"})
	p := attach(t, m, folder)
	if again := attach(t, m, folder); !again.Equal(p) {
		t.Fatalf("attaching again after a crash gives another project: %+v", again)
	}
	if p.InitialTip != target || p.IntegrationRef != "refs/heads/slop-machine/aaaaaaaaaaaa" {
		t.Fatalf("the project has no branch of its own at the current target: %+v", p)
	}
	fresh := prepare(t, m, p, "")
	if fresh.Base != target || fresh.Path == oldWorker.Path {
		t.Fatal("fresh worker reused archived base or path")
	}
	expectFile(t, fresh.Path, "operator.txt", "current checkout\n")
	expectFile(t, oldWorker.Path, "unpublished.txt", "archived work\n")
	gittest.Write(t, fresh.Path, "fresh.txt", "fresh work\n")
	current := integrate(t, m, p, capture(t, m, fresh, "fresh.txt"))
	if got := gittest.Git(t, folder, "rev-parse", archived.IntegrationRef); got != oldIntegration.Commit {
		t.Fatal("the new attachment altered the earlier project's branch")
	}
	if got := gittest.Git(t, folder, "rev-parse", "HEAD"); got != target {
		t.Fatal("attachment altered the operator branch")
	}
	if tip, err := m.InternalTip(ctx, p); err != nil || tip != current.Commit {
		t.Fatalf("new private integration tip: %v", err)
	}
}
