package project

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
	"github.com/TKrisee/agent-chat/seed"
)

func TestPstackTaggedTeachRunsOneReadOnlyLeadReply(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	engine.cfg.Skills, err = skills.Open(ctx, t.TempDir(), engine.cfg.Store, embedded)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	db := engine.cfg.Store
	part := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[0].ID)
	if _, err := db.StartPartWorker(ctx, store.OperatorID, state.ProjectID, part, "", ""); err != nil {
		t.Fatal(err)
	}
	tagged, err := db.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "tagged-teach", ChannelID: state.ChannelID, Skill: "teach", TargetMemberID: "worker:" + part,
		Text: "Explain the current project.",
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := &policyFixtureRunner{response: `{"replies":[{"text":"This explanation came from the lead."}],"questions":[],"assumptions_changed":[],"review":null,"plan":null,"done":false}`}
	engine.cfg.Runner = backend
	state.Control, state.Parked, state.Turns = "pause", true, 2
	if err := engine.routeProjectMessage(ctx, state, tagged); err != nil {
		t.Fatal(err)
	}
	if backend.calls != 1 || len(backend.opens) != 1 || backend.opens[0].Role != "lead" ||
		!backend.opens[0].ReplyOnly || backend.opens[0].WritableRoot != "" ||
		state.Control != "pause" || !state.Parked || state.Turns != 2 {
		t.Fatal("tagged command did not remain a single read-only lead turn")
	}
	if !strings.Contains(backend.turns[0].Input, "No subagents") {
		t.Fatal("missing explicit no-fanout instruction")
	}
	history, err := db.Messages(ctx, store.OperatorID, state.ChannelID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history {
		if message.Text == "This explanation came from the lead." && message.Author.Kind == "lead" &&
			message.TargetMemberID == tagged.TargetMemberID {
			return
		}
	}
	t.Fatal("missing private lead reply")
}

func TestPstackCorrectPublishBlocksInstructionEditsAfterRevisionAndReload(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	tree, err := git.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "AGENTS.md"), []byte("Synthetic forbidden change"), 0600); err != nil {
		t.Fatal(err)
	}
	partCommit, err := git.Capture(ctx, tree, []string{"AGENTS.md"}, "Synthetic part")
	if err != nil {
		t.Fatal(err)
	}
	combined, err := git.Combine(ctx, state.Repository, partCommit)
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, state.Repository, combined.Worktree.Base, combined.Commit); err != nil {
		t.Fatal(err)
	}
	candidate, err := git.PrepareDelivery(ctx, state.Repository, state.Anchor, combined.Commit, "Synthetic revised correction")
	if err != nil {
		t.Fatal(err)
	}
	state.Delivery.Candidate, state.Delivery.Check.TreeID = candidate, candidate.Candidate
	state.CorrectMilestone = state.Plan.Milestone.Number
	next := state.Plan
	next.Revision++
	for i := range next.Parts {
		next.Parts[i].Skills = nil
	}
	applyRevision(state, next)
	state.Delivery.Review.Review.Revision = next.Revision
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	states, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recovered := states[state.ChannelID]
	if recovered == nil || !recovered.correctMilestoneActive() || planUsesCorrect(&recovered.Plan) {
		t.Fatal("correction milestone did not survive revision and reload")
	}
	if err := engine.publish(ctx, recovered); !errors.Is(err, errCorrectionInstructionEdit) {
		t.Fatalf("publication did not reject the exact candidate: %v", err)
	}
	publication, err := git.Recover(ctx, recovered.Repository, candidate)
	if err != nil || publication.Status == workspace.Published {
		t.Fatalf("forbidden candidate reached the delivery branch: %v %v", publication.Status, err)
	}
}
