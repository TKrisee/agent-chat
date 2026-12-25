package project

import (
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
	"github.com/TKrisee/slop-machine/seed"
)

// openSkills opens the skill library in the data folder dir, as the app does
// on every start.
func openSkills(t *testing.T, dir string, builtIn fs.FS) *skills.Library {
	t.Helper()
	library, err := skills.Open(dir, builtIn)
	if err != nil {
		t.Fatal(err)
	}
	return library
}

// noSkills is an empty library, seedSkills the shipped one.
func noSkills(t *testing.T) *skills.Library { return openSkills(t, t.TempDir(), nil) }

func seedSkills(t *testing.T) *skills.Library {
	builtIn, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	return openSkills(t, t.TempDir(), builtIn)
}

// freshRun readies state to run parts from a clean milestone with ten turns
// left and one worker slot per part.
func freshRun(e *Engine, state *projectState, parts ...partSpec) {
	state.Plan.Parts = parts
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Attempts = make(map[string]workspace.Worktree)
	state.Allowance = 10
	e.cfg.WorkerLimit = len(parts)
	e.slots = make(chan struct{}, len(parts))
}

func TestMissingOptionalPartSkillDoesNotBlockResumedPart(t *testing.T) {
	t.Parallel()
	e, state, filename := checkedDelivery(t)
	ctx := t.Context()
	part := state.Plan.Parts[0]
	const missing = "not-installed-fixture"
	part.Skills = []string{missing, "check-commands"}
	part.Check.Command, part.Narrow = "test -s independent.txt", true
	freshRun(e, state, part)
	state.Control = "stop"
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	db, state := restart(t, e, filename, state.ChannelID)
	e.cfg.Skills = seedSkills(t)
	opens := 0
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": connectorFixture(&opens)}}
	resume, err := db.QueueControl(ctx, state.ProjectID, "resume-fixture", "resume")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.handleControl(ctx, state, resume, "resume"); err != nil {
		t.Fatal(err)
	}
	if err := e.runParts(ctx, state, "fixture context"); err != nil || len(state.Completed) != 1 || opens != 1 {
		t.Fatalf("the restored plan did not complete its one part: %v", err)
	}
	if !slices.Equal(state.Plan.Parts[0].Skills, []string{"check-commands"}) {
		t.Fatal("resumed part lost the available skill or retained the missing skill")
	}
	state = loadState(t, e, state.ChannelID)
	if _, err := e.settlePartSkills(ctx, state, part); err != nil {
		t.Fatal(err)
	}
	thread := "thread:" + store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID)
	messages, err := db.FilterMessages(ctx, thread, "", false, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	notes := 0
	for _, message := range messages {
		if message.Author.Kind == "app" && strings.Contains(message.Text, missing) {
			notes++
		}
	}
	if notes != 1 {
		t.Fatalf("expected one durable note for the missing skill, got %d", notes)
	}
}
