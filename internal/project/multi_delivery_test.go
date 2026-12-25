package project

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

type multiDeliveryCheckFixture struct {
	noWorkerCommands
	run func(checks.Request)
}

func (f multiDeliveryCheckFixture) Run(_ context.Context, request checks.Request) (checks.Result, error) {
	f.run(request)
	zero := 0
	return checks.Result{TreeID: request.TreeID, Command: request.Command, Passed: true, ExitCode: &zero}, nil
}

func TestMultiDeliveryRecoversPartialDeliveryAndRechecksMovedFolders(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	git := e.cfg.Workspaces
	root := filepath.Dir(state.Repository.Folder)
	second, err := git.Create(ctx, filepath.Join(root, "package"))
	if err != nil {
		t.Fatal(err)
	}
	integrateFiles(t, git, second, gittest.Files{"part.txt": "milestone\n"})
	sibling, err := git.Create(ctx, filepath.Join(root, "dependency"))
	if err != nil {
		t.Fatal(err)
	}
	state.Members = []memberState{
		{ID: store.MainFolderID, Name: "app", Repository: state.Repository, Anchor: state.Members[0].Anchor},
		{ID: "package", Name: "package", Repository: second, Anchor: second.InitialTip},
		{ID: "dependency", Name: "dependency", Repository: sibling, Anchor: sibling.InitialTip},
	}
	// The tests part in the package folder checks what both parts made.
	state.Plan.Parts[0].Folder = store.MainFolderID
	state.Plan.Parts[1].Folder = "package"
	state.Plan.Parts[1].Dependencies = []string{"p-main"}
	prepareFolders(t, e, state, state.Delivery.Review)
	if len(state.Delivery.Members) != 2 {
		t.Fatalf("the unchanged folder got a candidate: %+v", state.Delivery.Members)
	}
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	accepted := state.Delivery.Members[0].Candidate
	if err := git.Deliver(ctx, state.Repository, accepted); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	// Restart immediately after Git delivers into the first folder.
	state = loadState(t, e, state.ChannelID)
	for _, repo := range []workspace.Project{second, sibling} {
		gittest.Write(t, repo.Folder, "outside.txt", "external movement\n")
	}
	// Only an operator file the delivery would replace holds it, and
	// the Lead asks about it.
	state.Allowance = 20
	withChangesLead(t, e, func(byPath map[string]string) operatorChangesTurn {
		question := "Is part.txt yours?"
		return operatorChangesTurn{Commit: []string{}, Ask: []string{byPath["package/part.txt"]}, CommitMessage: "Add part", Question: &question}
	})
	gittest.Write(t, second.Folder, "part.txt", "operator's own part\n")
	if err := e.execute(ctx, state); err != nil {
		t.Fatal(err)
	}
	cards, err := e.cfg.Store.OpenQuestions(ctx, state.ChannelID)
	if err != nil || !state.until().IsZero() || !e.parked(ctx, state) || len(cards) != 1 || cards[0].Card.QuestionCard.Assumption != "Files: package/part.txt" {
		t.Fatalf("a refused partly published delivery should wait for the one question: cards=%+v err=%v", cards, err)
	}
	for i, want := range []string{workspace.Delivered, workspace.Ready} {
		m := state.Delivery.Members[i]
		member, _ := state.member(m.ID)
		if got, err := git.DeliveryState(ctx, member.Repository, m.Candidate); err != nil || got != want {
			t.Fatalf("%s: delivery state %q, want %q: %v", m.ID, got, want, err)
		}
	}
	for _, repo := range []workspace.Project{second, sibling} {
		gittest.Git(t, repo.Folder, "add", "outside.txt")
		gittest.Git(t, repo.Folder, "commit", "-qm", "external")
	}
	var ran atomic.Int32
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(request checks.Request) {
		ran.Add(1)
		for _, path := range []string{filepath.Join(request.Worktree, "outside.txt"), filepath.Join(request.Worktree, "part.txt"), filepath.Join(request.Worktree, "..", "dependency", "outside.txt"), filepath.Join(request.Worktree, "..", "project", "result.txt")} {
			if _, err := os.ReadFile(path); err != nil {
				t.Errorf("combined check missing %s: %v", path, err)
			}
		}
	}}
	state = loadState(t, e, state.ChannelID)
	if _, err := e.cfg.Store.QueueAnswer(ctx, cards[0].ID, "throw-away", "", "reset"); err != nil {
		t.Fatal(err)
	}
	schedule, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- e.Run(schedule) }()
	waitFor(t, "the delivery the operator asked to try again", func() bool {
		state = loadState(t, e, state.ChannelID)
		return state.Done
	})
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 1 || state.Delivery != nil {
		t.Fatalf("unexpected resumed delivery: ran=%d done=%v", ran.Load(), state.Done)
	}

	if current := operatorHead(t, state.Repository); current != accepted.Candidate {
		t.Fatalf("first delivery was repeated: %s", current)
	}
	complete := 0
	snapshot, err := e.cfg.Store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range snapshot.Messages[state.ChannelID] {
		if message.Card == nil || message.Card.DeliveryCard == nil {
			continue
		}
		complete++
		if len(message.Card.DeliveryCard.Folders) != 2 {
			t.Fatalf("receipt does not identify both changed folders: %+v", message.Card.DeliveryCard)
		}
	}
	if complete != 1 {
		t.Fatalf("%d delivery cards instead of one", complete)
	}
}
