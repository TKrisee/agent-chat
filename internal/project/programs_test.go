package project

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

// fakePrograms can install everything but nosuch.
type fakePrograms struct{ allowed, installed []string }

func (f *fakePrograms) Find(_ context.Context, name string) (string, error) {
	if name == "nosuch" {
		return "", errors.New("the app can't install nosuch")
	}
	return name + " isn't on this computer. The app can install it.", nil
}
func (f *fakePrograms) Missing(_ context.Context, name string) bool {
	return !slices.Contains(f.allowed, name)
}
func (f *fakePrograms) Allow(names ...string) { f.allowed = append(f.allowed, names...) }
func (f *fakePrograms) Install(_ context.Context, name string) error {
	f.installed = append(f.installed, name)
	return nil
}

func needing(part partSpec, name, what string) partSpec {
	part.AccessNeeds = []accessRequest{{Access: "program", Program: name, What: what}}
	return part
}

// The start card names what is missing, and Start is the yes to it.
func TestStartAllowsTheProgramsOnItsCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	turn := startTurn("A small game.")
	turn.Plan.Parts[0] = needing(turn.Plan.Parts[0], "godot", "Godot, a free game engine")
	unknown := startTurn("A small game.")
	unknown.Plan.Parts[0] = needing(unknown.Plan.Parts[0], "nosuch", "Something")
	e, agents, s := waitingProject(t, unknown, turn)
	programs := &fakePrograms{}
	e.cfg.Programs = programs
	handled(t, e.execute(ctx, s))
	if last := agents.inputs[len(agents.inputs)-1]; !strings.Contains(last, "the app can't install nosuch") {
		t.Fatalf("the Lead isn't told that its program can't be installed: %s", last)
	}
	card := openCard(t, e, s.ChannelID)
	if card.Card.Start.Installs != "Godot, a free game engine (godot)" || len(programs.allowed) != 0 {
		t.Fatalf("the card doesn't say what the app installs: %+v", card.Card.Start)
	}
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, card, "", startOption)))
	if s = loadState(t, e, s.ChannelID); !slices.Equal(programs.allowed, []string{"godot"}) || e.partAccess(ctx, s, s.Plan.Parts[0]) != nil {
		t.Fatalf("Start didn't allow the program: %v", programs.allowed)
	}
}

// A program that a later milestone needs is asked for on one card with all
// the others, and installed when its part starts.
func TestALaterMilestoneAsksOnceForItsPrograms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	programs := &fakePrograms{}
	e.cfg.Programs, s.Delivery, s.Completed = programs, nil, map[string]partReceipt{}
	parts := s.Plan.Parts
	parts[0], parts[1] = needing(parts[0], "godot", "Godot, a free game engine"), needing(parts[1], "node@22", "Node.js")
	if asked, err := e.pauseForPermission(ctx, s, e.partAccess(ctx, s, parts[0]), parts[0].ID); err != nil || !asked {
		t.Fatalf("the part didn't ask: %v %v", asked, err)
	}
	card := openCard(t, e, s.ChannelID)
	if card.Card.Question != "This project needs Godot, a free game engine (godot), and Node.js (node@22). Allow it?" || card.Card.Permission.Programs != "godot node@22" {
		t.Fatalf("one card for both: %+v", card.Card.QuestionCard)
	}
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, card, "", "allow_permission")))
	for _, part := range parts[:2] {
		handled(t, e.partAccess(ctx, s, part))
		handled(t, e.installPrograms(ctx, s, part))
	}
	if !slices.Equal(programs.installed, []string{"godot", "node@22"}) {
		t.Fatalf("installed %v", programs.installed)
	}
	if on, err := e.cfg.Store.PermissionOn(ctx, store.PermissionRequest{ProjectID: s.ProjectID, Kind: "workerCommandsOutsideSandbox"}); err != nil || on {
		t.Fatalf("a yes to programs changed the project's settings: %v %v", on, err)
	}
}
