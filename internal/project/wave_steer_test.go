package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type testWorkerSteer func(context.Context, string) error

func (f testWorkerSteer) Steer(ctx context.Context, prompt string) error { return f(ctx, prompt) }

func TestWaveSteerBindsCorrectedReportToLiveAcknowledgment(t *testing.T) {
	old := partSpec{ID: "p-order", Goal: "Sort by arrival"}
	revised := partSpec{ID: old.ID, Goal: "Sort by guest name and update the README", Check: checkSpec{Command: "go test ./..."}}
	next := plan{Revision: 2, Parts: []partSpec{revised}, Changes: planChanges{Cancel: []string{old.ID}, Add: []string{old.ID}}}
	update := &waveUpdate{Ordinary: true, Correction: "private raw text must never be copied", Output: leadTurn{Plan: &next}}
	for _, name := range []string{"active", "late", "rejected", "private", "claude"} {
		t.Run(name, func(t *testing.T) {
			var w waveSteer
			input := *update
			input.Ordinary = name != "private"
			calls := 0
			chatter := &workerChatter{}
			if name == "claude" {
				chatter.author.Provider = "claude"
			}
			w.bind(testWorkerSteer(func(_ context.Context, text string) error {
				calls++
				if !chatter.muted.Load() {
					t.Fatal("receipt-bearing steer started before worker chatter was muted")
				}
				if !strings.Contains(text, revised.Goal) || !strings.Contains(text, revised.Check.Command) || strings.Contains(text, input.Correction) {
					t.Fatalf("steer did not send only the accepted assignment: %q", text)
				}
				if name == "late" {
					w.closed.Store(true)
				}
				if name == "rejected" {
					return errors.New("steer unavailable")
				}
				return nil
			}), chatter)
			if accepted := w.accept(t.Context(), &input, old); accepted != (name == "active") {
				t.Fatalf("steer accepted = %t", accepted)
			}
			if (name == "private" || name == "claude") && calls != 0 {
				t.Fatal("sent an ineligible correction into the live worker")
			}
			if part, _, _ := w.corrected("Completed arrival order"); part != nil {
				t.Fatal("accepted a stale result")
			}
			if name == "active" {
				part, summary, acknowledged := w.corrected("Sorted by guest name " + w.marker)
				if !acknowledged || part == nil || part.Check != revised.Check || summary != "Sorted by guest name" {
					t.Fatalf("incorrect corrected result: %+v %q %t", part, summary, acknowledged)
				}
			}
		})
	}
	if ordinaryWaveCorrection(store.Message{ThreadOf: "worker-part"}) || ordinaryWaveCorrection(store.Message{TargetMemberID: "worker:part"}) {
		t.Fatal("a scoped message must not use project-wide steering")
	}
}

func TestRoutedWavePartialSuccessKeepsOnlyVerifiedWorktree(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	var err error
	state.Anchor, err = engine.cfg.Workspaces.InternalTip(ctx, state.Repository)
	if err != nil {
		t.Fatal(err)
	}
	first, second := state.Plan.Parts[0], state.Plan.Parts[1]
	state.Attempts = make(map[string]workspace.Worktree)
	for _, part := range []partSpec{first, second} {
		tree, err := engine.cfg.Workspaces.Prepare(ctx, state.Repository, state.Anchor)
		if err != nil {
			t.Fatal(err)
		}
		state.Attempts[part.ID] = tree
	}
	message, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "multiple-corrections", ChannelID: state.ChannelID, Text: "Change both active features.",
	})
	if err != nil {
		t.Fatal(err)
	}
	newCheck := checkSpec{Command: "go test ./... -run TestChanged", Timeout: 15}
	route := liveCorrection{Route: "steer", Assignments: []liveCorrectionAssignment{
		{PartID: first.ID, Instruction: "Implement the first correction", Check: &newCheck},
		{PartID: second.ID, Instruction: "Implement the second correction", KeepEdits: true},
	}}
	if routedWaveUpdate(state, message, []partSpec{first}, route) != nil {
		t.Fatal("routed a correction to a part that was not live")
	}
	update := routedWaveUpdate(state, message, []partSpec{first, second}, route)
	if update == nil {
		t.Fatal("did not accept two independent assignments")
	}
	if err := engine.saveWaveUpdate(ctx, state, update); err != nil {
		t.Fatal(err)
	}
	var acknowledged waveSteer
	acknowledged.bind(testWorkerSteer(func(_ context.Context, prompt string) error {
		if !strings.Contains(prompt, route.Assignments[0].Instruction) || strings.Contains(prompt, route.Assignments[1].Instruction) {
			t.Fatalf("part received another part's instructions: %q", prompt)
		}
		return nil
	}), nil)
	if !acknowledged.accept(ctx, update, first) {
		t.Fatal("active part did not receive its correction")
	}
	firstRevised, _, _ := acknowledged.corrected("Changed " + acknowledged.marker)
	firstTree, secondTree := state.Attempts[first.ID], state.Attempts[second.ID]
	if err := os.WriteFile(filepath.Join(firstTree.Path, "corrected.txt"), []byte("first part corrected"), 0600); err != nil {
		t.Fatal(err)
	}
	commit, err := engine.cfg.Workspaces.Capture(ctx, firstTree, []string{"corrected.txt"}, "Apply the correction")
	if err != nil {
		t.Fatal(err)
	}
	exit := 0
	checked := checks.Result{TreeID: commit, Command: newCheck.Command, Passed: true, ExitCode: &exit}
	if err := engine.finishWaveUpdate(ctx, state, partResult{
		part: *firstRevised, tree: firstTree, steered: true, attempt: 1, commit: commit, check: checked, observedProof: true,
	}); err != nil {
		t.Fatal(err)
	}
	if state.Plan.Revision != 2 || state.Plan.Parts[0].Check != newCheck || state.Attempts[first.ID] != firstTree ||
		state.Attempts[second.ID].Path != "" || !slices.Contains(state.Retained, secondTree) ||
		state.RestartedParts[first.ID] != "" || state.RestartedParts[second.ID] != message.ID {
		t.Fatalf("did not separate adopted and fallback assignments: attempts=%+v restarts=%+v", state.Attempts, state.RestartedParts)
	}
	states, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = states[state.ChannelID]
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		data, err := os.ReadFile(filepath.Join(req.Worktree, "corrected.txt"))
		if err != nil || string(data) != "first part corrected" || req.Command != newCheck.Command {
			t.Fatalf("replayed wrong corrected check: %q, %q, %v", data, req.Command, err)
		}
		return checks.Result{TreeID: req.TreeID, Command: req.Command, Passed: true, ExitCode: &exit}, nil
	}}
	if err := engine.finishRoutedResults(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	if len(state.RoutedResults) != 0 || state.Completed[first.ID].AttemptHead != commit {
		t.Fatal("restart did not integrate the same verified correction")
	}
}

func TestStoppedWorkerReuseRequiresConfirmedExitAndExactOriginalBase(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	part := state.Plan.Parts[0]
	tree, err := engine.cfg.Workspaces.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	state.Attempts = map[string]workspace.Worktree{part.ID: tree}
	path := filepath.Join(tree.Path, "surviving.txt")
	if err := os.WriteFile(path, []byte("provisional work"), 0600); err != nil {
		t.Fatal(err)
	}
	result := partResult{part: part, tree: tree}
	if engine.canReuseStoppedAttempt(ctx, state, result) {
		t.Fatal("allowed reuse before process termination was confirmed")
	}
	result.reusable = true
	if !engine.canReuseStoppedAttempt(ctx, state, result) {
		t.Fatal("rejected compatible surviving edits on the registered base")
	}
	if _, err := engine.cfg.Workspaces.Capture(ctx, tree, []string{"surviving.txt"}, "A different worker HEAD"); err != nil {
		t.Fatal(err)
	}
	if engine.canReuseStoppedAttempt(ctx, state, result) {
		t.Fatal("allowed reuse after the registered worker HEAD changed")
	}
	if contents, err := os.ReadFile(path); err != nil || string(contents) != "provisional work" {
		t.Fatalf("the old worktree was modified: %q, %v", contents, err)
	}
}
