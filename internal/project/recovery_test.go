package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func checkedDelivery(t *testing.T) (*Engine, *projectState, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "store.sqlite3")
	db, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	git, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := db.Send(ctx, store.SendInput{ClientID: "request", ChannelID: store.ShopID, Text: "Build a tool"})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := git.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	p, c, err := db.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Tool", Folder: repo.Folder})
	if err != nil {
		t.Fatal(err)
	}

	combined := integrateFiles(t, git, repo, gittest.Files{"result.txt": "synthetic\n"})
	candidate, err := git.PrepareDelivery(ctx, repo, repo.InitialTip, combined, "First milestone", nil)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := git.PrepareFolders(ctx, []workspace.Checkout{{Project: repo, Commit: candidate.Candidate}})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Worktree = trees[0]
	plan, target := initialPlan()
	first := &projectState{
		ProjectID: p.ID, ChannelID: c.ID, Repository: repo,
		Requirements: []requirement{{ID: "r1", Text: "The command takes input."}, {ID: "r2", Text: "It refuses wrong input."}},
		Plan:         plan, Roadmap: []milestone{target}, Members: []memberState{mainMember(repo, repo.InitialTip)},
		Delivery: &deliveryIntent{
			Members: []memberDelivery{{ID: store.MainFolderID, Candidate: candidate}},
			Review:  leadTurn{Review: &review{Milestone: 1, Revision: 1, Verdict: "accept", Summary: "Synthetic verified review"}, Done: true},
			// This fixture represents a check receipt already persisted before the
			// crash. The test focuses on the delivery-to-receipt boundary.
			Check: &checks.Result{Passed: true, TreeID: candidate.Candidate, Command: "go test ./..."},
		},
	}
	engine := newEngine(Config{Skills: noSkills(t), Store: db, Workspaces: git, ContextDir: root, Checks: shellChecks{}})
	if err := engine.save(ctx, first); err != nil {
		t.Fatal(err)
	}
	return engine, first, path
}

// restart opens the engine's database again, as a restart of the app does,
// and returns it with the channel's saved project.
func restart(t *testing.T, e *Engine, path, channelID string) (*store.Store, *projectState) {
	t.Helper()
	if err := e.cfg.Store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e.cfg.Store = db
	return db, loadState(t, e, channelID)
}

// loadState reads the channel's project from the database, as a start of the
// app does.
func loadState(t *testing.T, e *Engine, channelID string) *projectState {
	t.Helper()
	states, err := e.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if states[channelID] == nil {
		t.Fatal("the project's state is not in the database")
	}
	return states[channelID]
}

// patience only ends a test that hangs, so a busy computer doesn't fail one.
const patience = time.Minute

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > patience {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// limitedLead is a Lead whose provider allowance is exhausted until reset.
type limitedLead struct{ reset time.Time }

func (l limitedLead) Open(context.Context, runner.SessionOptions) (runner.Channel, error) {
	return nil, &modelOutcomeError{Outcome: runner.OutcomeLimited, Detail: "usage limit", Provider: "codex"}
}
func (limitedLead) Close() error { return nil }
func (l limitedLead) ProviderReset(context.Context, string) (time.Time, error) {
	return l.reset, nil
}

// changedPlan is a provider whose allowance came back before its reset.
type changedPlan struct {
	limitedLead
	back *bool
}

func (c changedPlan) ProviderLimited(_ context.Context, provider string) bool {
	return provider != "claude" || !*c.back
}

func TestWorkGoesOnOnceTheAllowanceIsBackEarly(t *testing.T) {
	t.Parallel()
	t.Run("both out at once", func(t *testing.T) {
		workGoesOnOnceClaudeIsBack(t, nil, &runner.LimitError{Provider: "codex", Also: []string{"claude"}}, 48*time.Hour)
	})
	t.Run("no reset known", func(t *testing.T) {
		workGoesOnOnceClaudeIsBack(t, nil, &runner.LimitError{Provider: "codex", Also: []string{"claude"}}, -time.Hour)
	})
	t.Run("side by side", func(t *testing.T) {
		workGoesOnOnceClaudeIsBack(t, nil, errors.Join(partExecutionError("p-main", &runner.LimitError{Provider: "codex"}), partExecutionError("p-tests", &runner.LimitError{Provider: "claude"})), 48*time.Hour)
	})
	t.Run("one took over from the other", func(t *testing.T) {
		workGoesOnOnceClaudeIsBack(t, map[string]*modelOutcomeError{"p-main": {Outcome: runner.OutcomeLimited, Provider: "claude"}}, &runner.LimitError{Provider: "codex"}, 48*time.Hour)
	})
}

// A limit that the usage doesn't show can't be seen to end, so only Resume
// ends that wait: the work would run into it again every minute.
func TestALimitTheUsageDoesNotShowWaitsForResume(t *testing.T) {
	t.Parallel()
	ctx, shown := t.Context(), true
	engine, state, _ := checkedDelivery(t)
	engine.cfg.Runner = changedPlan{limitedLead{}, &shown}
	if waits, err := engine.waitForProvider(ctx, state, &runner.LimitError{Provider: "claude"}); !waits || err != nil {
		t.Fatal(waits, err)
	}
	if err := errors.Join(engine.wakeEarly(ctx, nil), engine.applyHanded(ctx, state)); err != nil || !state.paused() {
		t.Fatalf("paused %v: %v", state.paused(), err)
	}
}

// Only the part an access card is for still waits once the allowance is back.
func TestAnOpenCardKeepsItsPartsOverALimit(t *testing.T) {
	t.Parallel()
	ctx, back := t.Context(), false
	engine, state, _ := checkedDelivery(t)
	engine.cfg.Runner = changedPlan{limitedLead{}, &back}
	state.Wait = &operatorWait{Kind: waitAccess, CardID: "card", Payload: waitPayload{Parts: []string{"p-main"}}}
	if waits, err := engine.waitForProvider(ctx, state, &runner.LimitError{Provider: "claude"}); !waits || err != nil || !state.onHold() {
		t.Fatalf("held %v: %v", state.onHold(), err)
	}
	back = true
	if err := errors.Join(engine.wakeEarly(ctx, nil), engine.applyHanded(ctx, state)); err != nil || state.onHold() || len(state.Wait.Payload.Parts) != 1 {
		t.Fatalf("held %v, wait %+v: %v", state.onHold(), state.Wait, err)
	}
}

func workGoesOnOnceClaudeIsBack(t *testing.T, limited map[string]*modelOutcomeError, cause error, until time.Duration) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	reset, back := time.Now().Add(until), false
	engine.cfg.Runner = changedPlan{limitedLead{reset}, &back}
	state.limited = limited
	if waits, err := engine.waitForProvider(ctx, state, cause); !waits || err != nil || state.limited != nil || !slices.Equal(state.Wait.Payload.Providers, []string{"claude", "codex"}) {
		t.Fatal(waits, err, state.limited, state.Wait)
	}
	for _, back = range []bool{false, true} {
		resting := map[string]*leadRests{state.ChannelID: {state.ChannelID, []string{"codex", "claude"}, reset}, "other": {"other", []string{"codex"}, reset}}
		if err := engine.wakeEarly(ctx, resting); err != nil {
			t.Fatal(err)
		}
		if err := engine.applyHanded(ctx, loadState(t, engine, state.ChannelID)); err != nil {
			t.Fatal(err)
		}
		if paused := loadState(t, engine, state.ChannelID).paused(); paused == back || resting["other"] == nil || (resting[state.ChannelID] == nil) != back {
			t.Fatalf("allowance back %v: paused %v, resting %v", back, paused, resting)
		}
	}
}

// runEngine runs the engine's loop until the test ends and returns the
// loop's context.
func runEngine(t *testing.T, e *Engine) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	stopped := make(chan error, 1)
	go func() { stopped <- e.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("engine shutdown: %v", err)
		}
	})
	return ctx
}

func TestRecoverPublishedMilestoneWritesOneDurableReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	engine, first, path := checkedDelivery(t)
	db, git := engine.cfg.Store, engine.cfg.Workspaces
	repo, candidate := first.Repository, *candidateOf(first)
	channel := first.ChannelID
	if err := git.Deliver(ctx, repo, candidate); err != nil {
		t.Fatalf("deliver fixture: %v", err)
	}
	db, _ = restart(t, engine, path, channel)
	for range 2 {
		state := loadState(t, engine, channel)
		if !state.Done {
			if err := engine.execute(ctx, state); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Replay the stale persisted intent once more as a crash at the next
	// boundary (after the receipt, before journal advancement).
	if err := engine.deliver(ctx, first); err != nil {
		t.Fatal(err)
	}
	history, err := db.FilterMessages(ctx, channel, "", false, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	// One delivery, and the Lead learns from it once.
	if len(history) != 2 || history[1].Skill != "learn" || history[0].Kind != "delivery" || history[0].Card == nil ||
		history[0].Card.DeliveryCard == nil || !slices.Equal(history[0].Card.DeliveryCard.ChangedFiles, []string{"result.txt"}) {
		t.Fatalf("unexpected receipt history: %+v", history)
	}
	if state, err := git.DeliveryState(ctx, repo, candidate); err != nil || state != workspace.Delivered {
		t.Fatalf("delivery state: %q %v", state, err)
	}
}

func TestQueuedInputOrPausedTargetCannotPublishCheckedDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	msg, err := engine.cfg.Store.Send(ctx, store.SendInput{
		ClientID: "correction", ChannelID: state.ChannelID, Text: "Use a different output format."})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliver(ctx, state); !errors.Is(err, errInputPending) {
		t.Fatalf("queued correction allowed publication: %v", err)
	}
	// The message goes to the Lead's review of the delivery; nothing holds it.
	if err := engine.execute(ctx, state); !errors.Is(err, errInputPending) || engine.parked(ctx, state) {
		t.Fatalf("queued correction held the project: %v parked=%v", err, engine.parked(ctx, state))
	}
	if err := engine.cfg.Store.MarkProjectInput(ctx, msg.ID); err != nil {
		t.Fatal(err)
	}
	state.pause(time.Time{}, "")
	if err := engine.deliver(ctx, state); err == nil {
		t.Fatal("a paused project allowed publication")
	}
	if got, err := engine.cfg.Workspaces.DeliveryState(ctx, state.Repository, *candidateOf(state)); err != nil || got != workspace.Ready {
		t.Fatalf("candidate moved despite the delivery gate: %q %v", got, err)
	}
}

// Startup and a clean stop remove the copies no part, delivery or check
// uses, saving a copy's unsaved work on an archive ref first, and keep
// the copies the project still uses.
func TestStartupAndCleanStopCleanOnlyUnusedCopies(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	startup, err := git.PrepareWork(ctx, []workspace.Checkout{{Project: state.Repository, Commit: state.Members[0].Anchor}})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, startup.Path, "unsaved.txt", "unsaved work\n")
	working, err := git.Prepare(ctx, state.Repository, state.Members[0].Anchor)
	if err != nil {
		t.Fatal(err)
	}
	state.Done = true
	state.Attempts = map[string]workspace.Worktree{state.Plan.Parts[0].ID: working}
	if err := engine.save(ctx, state); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- engine.Run(runCtx) }()
	waitFor(t, "startup to remove an unused copy", func() bool {
		_, err := os.Stat(startup.Path)
		return os.IsNotExist(err)
	})
	saved := "refs/agentchat/archives/" + state.ProjectID + "/" + filepath.Base(filepath.Dir(startup.Path))
	if got := gittest.Git(t, state.Repository.Folder, "show", saved+":unsaved.txt"); got != "unsaved work" {
		t.Fatalf("the archive ref lost the unsaved file: %q", got)
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	// A copy left by work the stop interrupted: an engine stopped before it
	// starts still cleans up as it ends.
	shutdown, err := git.Prepare(ctx, state.Repository, state.Members[0].Anchor)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(runCtx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shutdown.Path); !os.IsNotExist(err) {
		t.Fatalf("a clean stop kept an unused copy: %v", err)
	}
	if _, err := os.Stat(working.Path); err != nil {
		t.Fatalf("a part's copy was removed: %v", err)
	}
	if _, err := os.Stat(candidateOf(state).Worktree.Path); err != nil {
		t.Fatalf("pending candidate was removed: %v", err)
	}
}

type retainedCheckFixture struct {
	noWorkerCommands
	run func(checks.Request) (checks.Result, error)
}

func (f retainedCheckFixture) Run(_ context.Context, req checks.Request) (checks.Result, error) {
	return f.run(req)
}

func TestLeadAndIntakeCannotOpenWritableChannels(t *testing.T) {
	t.Parallel()
	engine := newEngine(Config{Skills: noSkills(t)})
	for _, role := range []string{"lead", "intake"} {
		if _, err := engine.open(t.Context(), t.TempDir(), role, "low", "", true); err == nil {
			t.Fatalf("%s opened a writable channel", role)
		}
	}
}

func TestCompletedProjectFollowUpKeepsPublicationAnchorAndStartsNewMilestone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	state.Delivery, state.Done = nil, true
	anchor := state.Members[0].Anchor
	before := state.Plan
	number := len(state.Roadmap) + 1
	_, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "status", ChannelID: state.ChannelID, Text: "Add a status flag."})
	if err != nil {
		t.Fatal(err)
	}
	request := "r-status"
	follow := plan{
		Revision: before.Revision + 1, BasedOn: &before.Revision,
		Milestone: milestone{Number: number, Title: "Status", TryIt: "run status", Requirements: []string{request}},
		Parts:     []partSpec{{ID: "p-status", Title: "Status", Goal: "Add a status flag", Requirements: []string{request}, Check: checkSpec{Command: "go test ./...", Timeout: 30}}},
	}
	data, err := json.Marshal(leadTurn{Plan: &follow, Roadmap: &roadmapChange{Requirements: []requirement{{ID: request, Text: "It has a status flag."}}, Milestones: []milestone{follow.Milestone}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := &policyFixtureRunner{response: string(data)}
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": backend}}
	e.leads, e.leadMCP = map[string]runner.Channel{}, map[string]string{}
	state.Allowance = 10
	if err := answerChat(t, e, state); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(backend.turns[0].Input, "Everything planned so far is delivered") {
		t.Fatalf("the Lead was not told the roadmap is complete: %s", backend.turns[0].Input)
	}
	added := slices.ContainsFunc(state.Requirements, func(r requirement) bool { return r.ID == request })
	if state.Done || state.Members[0].Anchor != anchor || len(state.Roadmap) != number || state.Plan.Revision != follow.Revision || state.Turns != 0 || state.Allowance != 9 || !added {
		t.Fatalf("completed roadmap was not safely extended: %+v", state)
	}
	if pending, err := e.cfg.Store.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("the follow-up was not consumed with the new plan: %v %v", pending, err)
	}
}

// A message that arrives while a reviewed milestone waits for delivery goes
// to the Lead once. A corrected plan drops the candidate; a reply alone lets
// the reviewed delivery go ahead. The Lead never reviews it a second time.
func TestFollowUpDuringHeldDeliveryRevisesOrDelivers(t *testing.T) {
	t.Parallel()
	for _, revise := range []bool{false, true} {
		t.Run(fmt.Sprintf("revise=%v", revise), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			e, state, _ := checkedDelivery(t)
			state.Done, state.Allowance = false, 10
			candidate := state.Delivery.Members[0].Candidate.Worktree
			_, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "note", ChannelID: state.ChannelID, Text: "Also print a version line."})
			if err != nil {
				t.Fatal(err)
			}
			out := leadTurn{Replies: []reply{{Text: "The checked work already covers that."}}}
			if revise {
				next := state.Plan
				prior := next.Revision
				next.Revision, next.BasedOn = prior+1, &prior
				next.Parts = slices.Clone(next.Parts)
				next.Parts[0].ID, next.Parts[0].Goal = "p-version", "Print the usage and a version line"
				next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}}
				out = leadTurn{Plan: &next}
			}
			data, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			backend := &policyFixtureRunner{response: string(data)}
			e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": backend}}
			e.leads, e.leadMCP = map[string]runner.Channel{}, map[string]string{}
			if err := answerChat(t, e, state); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(backend.turns[0].Input, "The finished milestone is being checked and delivered.") {
				t.Fatalf("the Lead was not told a delivery waits: %s", backend.turns[0].Input)
			}
			if pending, err := e.cfg.Store.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("the Lead's turn did not settle the message: %v %v", pending, err)
			}
			if !revise {
				if state.Delivery == nil || state.Delivery.Members[0].Candidate.Worktree.Path != candidate.Path {
					t.Fatal("a reply without a plan dropped the reviewed delivery")
				}
				return
			}
			if state.Delivery != nil || state.Plan.Revision != 2 || slices.Contains(state.liveCopies(), candidate.Path) {
				t.Fatalf("a corrected plan did not replace the delivery: delivery=%v revision=%d", state.Delivery != nil, state.Plan.Revision)
			}
		})
	}
}

// A blocking question holds the delivery until the customer answers it, and
// also when the app is off at that time. The Lead reads the answer like any
// message, and it stays with the project.
func TestBlockingQuestionHoldsTheDeliveryUntilItIsAnswered(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, path := checkedDelivery(t)
	candidate := candidateOf(state).Candidate
	for range 2 {
		if err := e.saveQuestions(ctx, state, []question{{Text: "Which output format should be used?", Blocking: true, Options: []choice{{Label: "Use plain text"}}}}, "checked-review"); err != nil {
			t.Fatal(err)
		}
	}
	open, err := e.cfg.Store.OpenQuestions(ctx, state.ChannelID)
	if err != nil || len(open) != 1 || !e.parked(ctx, state) {
		t.Fatalf("question was not recorded once as blocking: %+v %v", open, err)
	}
	if err := e.deliver(ctx, state); err == nil {
		t.Fatal("blocked question permitted local delivery")
	}
	state.Control = "pause" // An answer doesn't end a pause.
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	answer, err := e.cfg.Store.QueueAnswer(ctx, open[0].ID, "format-answer", "", open[0].Card.Options[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	_, s := restart(t, e, path, state.ChannelID)
	if e.hasOpenQuestion(ctx, s) || s.Control != "pause" || candidateOf(s).Candidate != candidate {
		t.Fatalf("the answer didn't settle the question alone: %+v", s)
	}
	if err := e.forLead(ctx, s, &seat{member: leadID(s.ProjectID), channelID: s.ChannelID}); err != nil || !e.given[answer.ID] {
		t.Fatalf("the Lead doesn't read the answer: %v", err)
	}
	if answers, err := e.answers(ctx, s); err != nil || len(answers) != 1 || !strings.Contains(answers[0], "Use plain text") {
		t.Fatalf("the project forgot the answer: %q %v", answers, err)
	}
}

// keptPartRevision is a revision that keeps only a second merged part
// (p-kept) and cancels the first (p-cancel).
type keptPartRevision struct {
	tree         workspace.Worktree
	workerCommit string
	second       workspace.Integration
	kept         partSpec
	next         plan
}

// newKeptPartRevision drops the checked delivery and merges a part that
// writes file with content on top of the first part.
func newKeptPartRevision(t *testing.T, engine *Engine, state *projectState, file, content string) keptPartRevision {
	t.Helper()
	ctx := t.Context()
	git := engine.cfg.Workspaces
	firstTip := candidateOf(state).Tip
	state.Delivery = nil
	tree, err := git.Prepare(ctx, state.Repository, firstTip)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, tree.Path, file, content)
	workerCommit, err := git.Commit(ctx, tree, "Kept part")
	if err != nil {
		t.Fatal(err)
	}
	second, err := git.Combine(ctx, state.Repository, firstTip, firstTip, workerCommit, "Kept part")
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, state.Repository, firstTip, second.Commit); err != nil {
		t.Fatal(err)
	}
	canceled, kept := state.Plan.Parts[0], state.Plan.Parts[0]
	canceled.ID, kept.ID = "p-cancel", "p-kept"
	state.Plan.Parts = []partSpec{canceled, kept}
	state.Completed = map[string]partReceipt{
		"p-cancel": {ID: "p-cancel", Integration: workspace.Integration{Commit: firstTip, Worktree: workspace.Worktree{Base: state.Members[0].Anchor}}},
		kept.ID:    {ID: kept.ID, Integration: second},
	}
	next := state.Plan
	next.Revision++
	next.Parts = []partSpec{kept}
	next.Changes.Keep = []string{kept.ID}
	return keptPartRevision{tree: tree, workerCommit: workerCommit, second: second, kept: kept, next: next}
}

func TestRevisionRebuildPreservesKeptPartAndDropsCanceledPart(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	r := newKeptPartRevision(t, engine, state, "kept.txt", "kept\n")
	second, kept, next := r.second, r.kept, r.next
	exit := 0
	receipt := state.Completed[kept.ID]
	receipt.Check = checks.Result{TreeID: r.workerCommit, Command: kept.Check.Command, Passed: true, ExitCode: &exit}
	state.Completed[kept.ID] = receipt
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		t.Fatal("revision replay must not rerun part checks")
		return checks.Result{}, nil
	}}
	if err := engine.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	// A crash after the revision moved the ref but before the plan was saved:
	// the restart goes back to the saved parts' chain.
	if err := engine.stageRevision(ctx, state, next); err != nil {
		t.Fatal(err)
	}
	state = loadState(t, engine, state.ChannelID)
	if err := engine.syncIntegration(ctx, state); err != nil {
		t.Fatal(err)
	}
	if tip, err := git.InternalTip(ctx, state.Repository); err != nil || tip != second.Commit {
		t.Fatalf("restart did not go back to the saved chain: %s %v", tip, err)
	}
	if err := engine.stageRevision(ctx, state, next); err != nil {
		t.Fatal(err)
	}
	applyRevision(state, next)
	if err := engine.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	state = loadState(t, engine, state.ChannelID)
	if err := engine.syncIntegration(ctx, state); err != nil {
		t.Fatal(err)
	}
	tip, err := git.InternalTip(ctx, state.Repository)
	if err != nil || tip != state.Completed[kept.ID].Integration.Commit || tip == second.Commit {
		t.Fatalf("private ref was not advanced to the checked revised chain: %s %v", tip, err)
	}
	if _, err := os.Stat(filepath.Join(state.Repository.Folder, "kept.txt")); !os.IsNotExist(err) {
		t.Fatalf("revision touched the user's checkout: %v", err)
	}
}

// The plan lists a part before the one whose file it changed. When a third part
// goes, both stay done, and what lies before it isn't touched.
func TestKeptPartsGoTogetherInTheirFirstOrder(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	part, tip := state.Plan.Parts[0], state.Members[0].Anchor
	if err := git.Advance(ctx, state.Repository, candidateOf(state).Tip, tip); err != nil {
		t.Fatal(err)
	}
	state.Delivery, state.Plan.Parts, state.Completed = nil, nil, map[string]partReceipt{}
	for _, work := range []struct{ id, file, content string }{
		{"p-drawing", "drawing.txt", "one\n"}, {"p-redrawn", "drawing.txt", "one\ntwo\n"}, {"p-sounds", "sounds.txt", "la\n"}, {"p-joined", "game.txt", "joined\n"},
	} {
		tree, err := git.Prepare(ctx, state.Repository, tip)
		if err != nil {
			t.Fatal(err)
		}
		gittest.Write(t, tree.Path, work.file, work.content)
		commit, err := git.Commit(ctx, tree, work.id)
		if err != nil {
			t.Fatal(err)
		}
		combined, err := git.Combine(ctx, state.Repository, tip, tip, commit, work.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := git.Advance(ctx, state.Repository, tip, combined.Commit); err != nil {
			t.Fatal(err)
		}
		tip, part.ID = combined.Commit, work.id
		state.Plan.Parts = append([]partSpec{part}, state.Plan.Parts...)
		state.Completed[work.id] = partReceipt{ID: work.id, Integration: combined}
	}
	redrawn := state.Completed["p-redrawn"].Integration.Commit
	delete(state.Completed, "p-sounds")
	if err := engine.syncIntegration(ctx, state); err != nil {
		t.Fatal(err)
	}
	joined := state.Completed["p-joined"].Integration
	if len(state.Completed) != 3 || state.Completed["p-redrawn"].Integration.Commit != redrawn || joined.Worktree.Base != redrawn {
		t.Fatalf("finished work was taken back or moved: %+v", state.Completed)
	}
	if tip, err := git.InternalTip(ctx, state.Repository); err != nil || tip != joined.Commit ||
		gittest.Git(t, state.Repository.Folder, "ls-tree", "--name-only", tip, "drawing.txt", "sounds.txt", "game.txt") != "drawing.txt\ngame.txt" {
		t.Fatalf("the combined work isn't the kept parts: %s %v", tip, err)
	}
}

func TestSkillInvocationUsesTheQuotedMessageOrTheProject(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	const name = "check-wording"
	if err := engine.cfg.Skills.Save(name, "Explain the selected text", "Explain the visible result.", nil); err != nil {
		t.Fatal(err)
	}
	quote, err := engine.cfg.Store.Send(ctx, store.SendInput{
		ClientID: "skill-quote", ChannelID: state.ChannelID, Text: "Explain the whole quoted sentence.",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := engine.cfg.Store.Send(ctx, store.SendInput{
		ClientID: "skill-invocation", ChannelID: state.ChannelID, ReplyTo: quote.ID, Skill: name,
	})
	if err != nil {
		t.Fatal(err)
	}
	picks, prompt, err := engine.invocation(ctx, msg)
	if err != nil || len(picks) != 1 || !strings.Contains(prompt, quote.Text) || !strings.Contains(prompt, picks[0].Path) {
		t.Fatalf("invocation lost its quoted material or skill: %v", err)
	}
	msg.ReplyTo = nil
	if _, prompt, err = engine.invocation(ctx, msg); err != nil || !strings.Contains(prompt, "current project") {
		t.Fatalf("bare skill did not use the project: %v", err)
	}
	msg.ChannelID = store.ShopID
	if _, _, err := engine.invocation(ctx, msg); err == nil {
		t.Fatal("a bare Shop skill without a topic should ask for one")
	}
	if err := engine.cfg.Skills.Archive(name, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.invocation(ctx, msg); err == nil {
		t.Fatal("an archived skill was used")
	}
}

func TestStaleLeadChannelReopensOnceWithoutChargingRejectedTurn(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	backend := &policyFixtureRunner{}
	effort := "high"
	model := "old-lead"
	router := &runner.Router{
		Providers: map[string]runner.Runner{"codex": backend},
		Resolve: func(_ context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
			opts.Provider, opts.Model, opts.Effort = "codex", model, effort
			return opts, nil
		},
		Validate: func(_ context.Context, opts runner.SessionOptions) error {
			if opts.Effort != effort || opts.Model != model {
				return runner.ErrChannelPolicyChanged
			}
			return nil
		},
	}
	engine.cfg.Runner = router
	state.Allowance, state.Turns = 6, 2
	root := t.TempDir()
	channel, err := engine.open(ctx, root, "lead", "", "", false,
		turnScope{ProjectID: state.ProjectID, ReadRoots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	engine.leads = map[string]runner.Channel{state.ProjectID: channel}
	effort = "low"
	model = "new-lead"
	var response leadTurn
	if err := engine.askLead(ctx, channel, state, nil, "Reviewing", "Read the checked candidate", &response, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if backend.calls != 1 || len(backend.opens) != 2 || backend.opens[1].Effort != "low" || backend.opens[1].Model != model ||
		!strings.Contains(backend.turns[0].Input, "Read the checked candidate") ||
		backend.opens[1].WritableRoot != "" || !slices.Equal(backend.opens[1].ReadRoots, backend.opens[0].ReadRoots) ||
		engine.leads[state.ProjectID] != nil {
		t.Fatalf("reopened choice incorrect: paid=%d opens=%d", backend.calls, len(backend.opens))
	}
}

func TestKeptPartConflictingInRevisionDoesNotBlockCleanup(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	candidate := candidateOf(state).Worktree
	// The kept part edits the file the canceled part added, so Git can't
	// re-apply it on the milestone's start.
	r := newKeptPartRevision(t, engine, state, "result.txt", "synthetic\nkept\n")
	kept, next := r.kept, r.next
	if err := engine.stageRevision(ctx, state, next); err != nil {
		t.Fatal(err)
	}
	if _, done := state.Completed[kept.ID]; done {
		t.Fatal("a kept part Git couldn't re-apply still counts as done")
	}
	if len(state.left) != 1 || state.left[0].ID != kept.ID {
		t.Fatalf("its old folder stays until nothing runs: %v", state.left)
	}
	applyRevision(state, next)
	if err := engine.flushCleanup(ctx, state); err != nil {
		t.Fatalf("cleanup is blocked: %v", err)
	}
	for _, tree := range []workspace.Worktree{candidate, r.tree} {
		if _, err := os.Stat(tree.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("scratch checkout left behind: %s %v", tree.Path, err)
		}
	}
	if copies := strings.Count(gittest.Git(t, state.Repository.Folder, "worktree", "list", "--porcelain"), "worktree "); copies != 1 {
		t.Fatalf("%d copies are left besides the folder itself", copies-1)
	}
}

// candidateOf is the candidate of a single-folder project's delivery.
func candidateOf(s *projectState) *workspace.Delivery {
	return &s.Delivery.Members[0].Candidate
}

// operatorHead is the commit the operator's checked-out branch is at.
func operatorHead(t *testing.T, repo workspace.Project) string {
	t.Helper()
	return gittest.Git(t, repo.Folder, "rev-parse", "HEAD")
}
