package project

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type multiDeliveryCheckFixture struct{ run func(checks.Request) }

func (f multiDeliveryCheckFixture) Run(_ context.Context, request checks.Request) (checks.Result, error) {
	f.run(request)
	zero := 0
	return checks.Result{TreeID: request.TreeID, Command: request.Command, Passed: true, ExitCode: &zero}, nil
}
func (multiDeliveryCheckFixture) Prepare(context.Context, checks.PrepareRequest) (checks.Result, error) {
	panic("combined check unexpectedly uses app dependency setup")
}

func TestMultiDeliveryRecoversPartialPublishAndRechecksMovedInputs(t *testing.T) {
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	git := e.cfg.Workspaces
	root := filepath.Dir(state.Repository.Folder)
	second, err := git.Create(ctx, filepath.Join(root, "package"))
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := git.Create(ctx, filepath.Join(root, "dependency"))
	if err != nil {
		t.Fatal(err)
	}
	state.Members = []memberState{
		{ID: store.MainFolderID, Name: "app", Repository: state.Repository, Anchor: state.Anchor},
		{ID: "package", Name: "package", Repository: second, Anchor: second.InitialTip},
		{ID: "dependency", Name: "dependency", Repository: sibling, Anchor: sibling.InitialTip},
	}
	state.Plan.CheckFolder = "package"
	state.Plan.Check = checkSpec{Command: "go test ./...", Timeout: 30}
	proof, err := git.Prepare(ctx, second, second.InitialTip)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proof.Path, "part.txt"), []byte("milestone\n"), 0600); err != nil {
		t.Fatal(err)
	}
	commit, err := git.Capture(ctx, proof, []string{"part.txt"}, "part")
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, second, second.InitialTip, commit); err != nil {
		t.Fatal(err)
	}
	first := state.Delivery
	state.Delivery = nil
	intent, err := e.prepareMultiDelivery(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	state.MultiDelivery = intent
	intent.Review = first.Review
	if err := e.syncMultiInputs(ctx, state, intent); err != nil {
		t.Fatal(err)
	}
	vector := intent.vector()
	intent.CheckVector = vector
	intent.Check = checks.Result{Command: state.Plan.Check.Command, TreeID: vector, Passed: true}
	if err := e.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	accepted := *intent.Members[0].Candidate
	if result, err := git.Publish(ctx, state.Repository, accepted); err != nil || result.Status != workspace.Published {
		t.Fatalf("first publication: %v %v", result, err)
	}
	// Restart immediately after Git publishes but before its acknowledgement.
	loaded, err := e.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = loaded[state.ChannelID]
	for _, repo := range []workspace.Project{second, sibling} {
		if err := os.WriteFile(filepath.Join(repo.Folder, "outside.txt"), []byte("external movement\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.execute(ctx, state); err != nil {
		t.Fatal(err)
	}
	if state.WakeAt.IsZero() || !state.Parked {
		t.Fatal("dirty member did not schedule an automatic readiness retry")
	}
	if !state.MultiDelivery.Members[0].Published || state.MultiDelivery.Members[1].Published {
		t.Fatal("partial publication was not durably reconciled")
	}
	heldID := ""
	held, err := e.cfg.Store.Snapshot(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range held.Messages[state.ChannelID] {
		if message.Card != nil && message.Card.DeliveryCard != nil && message.Card.DeliveryCard.Pending {
			heldID = message.ID
		}
	}
	if heldID == "" {
		t.Fatal("partial publication did not create its held card")
	}

	for _, repo := range []workspace.Project{second, sibling} {
		for _, args := range [][]string{{"add", "outside.txt"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "external"}} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = repo.Folder
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("fixture external commit: %v %s", err, out)
			}
		}
	}
	var ran atomic.Int32
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(request checks.Request) {
		ran.Add(1)
		if request.TreeID == vector || len(request.CompositeReadRoots) != 2 {
			t.Errorf("check did not bind the moved vector: %+v", request)
		}
		for _, path := range []string{filepath.Join(request.Worktree, "outside.txt"), filepath.Join(request.Worktree, "part.txt"), filepath.Join(request.Worktree, "..", "dependency", "outside.txt"), filepath.Join(request.Worktree, "..", "project", "result.txt")} {
			if _, err := os.ReadFile(path); err != nil {
				t.Errorf("combined check missing %s: %v", path, err)
			}
		}
	}}
	loaded, err = e.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = loaded[state.ChannelID]
	// Exercise the real scheduler tick without waiting the production retry interval.
	state.WakeAt = time.Now().Add(20 * time.Millisecond)
	if err := e.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	schedule, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- e.Run(schedule) }()
	for delay := time.NewTicker(20 * time.Millisecond); ; {
		loaded, err = e.load(schedule)
		if err != nil {
			delay.Stop()
			t.Fatal(err)
		}
		state = loaded[state.ChannelID]
		if state.Done {
			delay.Stop()
			break
		}
		select {
		case err := <-finished:
			delay.Stop()
			t.Fatalf("scheduler stopped before delivery: %v", err)
		case <-schedule.Done():
			delay.Stop()
			t.Fatal("scheduler did not deliver after automatic retry")
		case <-delay.C:
		}
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 1 || state.MultiDelivery != nil {
		t.Fatalf("unexpected resumed delivery: ran=%d done=%v", ran.Load(), state.Done)
	}

	current, err := git.DeliveryTarget(ctx, state.Repository)
	if err != nil || current != accepted.Candidate {
		t.Fatalf("first publication was repeated: %s %v", current, err)
	}
	pending, complete := 0, 0
	snapshot, err := e.cfg.Store.Snapshot(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range snapshot.Messages[state.ChannelID] {
		if message.Card == nil || message.Card.DeliveryCard == nil {
			continue
		}
		if message.Card.DeliveryCard.Pending {
			pending++
		} else {
			complete++
			if message.ID != heldID {
				t.Fatal("final delivery did not update the existing held card")
			}
		}
		if len(message.Card.DeliveryCard.Folders) != 2 {
			t.Fatalf("receipt does not identify both changed folders: %+v", message.Card.DeliveryCard)
		}
	}
	if pending != 0 || complete != 1 {
		t.Fatalf("partial and complete cards: %d %d", pending, complete)
	}
}

func TestMultiDeliveryRetainsInputBehindExplicitResume(t *testing.T) {
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	state.Delivery = nil
	state.MultiDelivery = &multiDeliveryIntent{Revision: state.Plan.Revision, Milestone: state.Plan.Milestone.Number}
	send := func(id, text string) store.Message {
		t.Helper()
		message, err := e.cfg.Store.Send(ctx, state.RequesterID, store.SendInput{ClientID: id, ChannelID: state.ChannelID, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	old := send("queued-correction", "Change the result after this delivery.")
	if err := e.followUp(ctx, state, old); err != nil {
		t.Fatal(err)
	}
	if state.Hold != "input" || !state.Parked || state.MultiDelivery.deferInput(old) {
		t.Fatal("the queued correction did not stop automatic delivery")
	}
	resume := send("resume-delivery", "/resume")
	if err := e.handleControl(ctx, state, resume, "resume"); err != nil {
		t.Fatal(err)
	}
	newer := send("newer-correction", "Wait. Change the other result too.")
	restored, err := e.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = restored[state.ChannelID]
	if !state.MultiDelivery.deferInput(old) || state.MultiDelivery.deferInput(newer) {
		t.Fatal("resume did not fence exactly the prior queued input")
	}
	inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, message := range inputs {
		found[message.ID] = true
	}
	if !found[old.ID] || !found[newer.ID] || found[resume.ID] {
		t.Fatalf("queued project inputs not preserved: %v", found)
	}
}
