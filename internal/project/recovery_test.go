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

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
	"github.com/TKrisee/agent-chat/seed"
)

func checkedDelivery(t *testing.T) (*Engine, *projectState, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "store.sqlite3")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	git, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = git.Close() })
	source, err := db.Send(ctx, store.OperatorID, store.SendInput{ClientID: "request", ChannelID: store.ShopID, Text: "Build a tool"})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := git.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	p, c, err := db.CreateProjectForInput(ctx, store.OperatorID, source.ID, store.ProjectInput{Name: "Tool", Folder: repo.Folder})
	if err != nil {
		t.Fatal(err)
	}

	part, err := git.Prepare(ctx, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(part.Path, "result.txt"), []byte("synthetic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	provisional, err := git.Capture(ctx, part, []string{"result.txt"}, "Part")
	if err != nil {
		t.Fatal(err)
	}
	combined, err := git.Combine(ctx, repo, provisional)
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, repo, combined.Worktree.Base, combined.Commit); err != nil {
		t.Fatal(err)
	}
	candidate, err := git.PrepareDelivery(ctx, repo, repo.InitialTip, combined.Commit, "First milestone")
	if err != nil {
		t.Fatal(err)
	}
	plan, target := initialPlan()
	first := &projectState{
		ProjectID: p.ID, ChannelID: c.ID, RequesterID: store.OperatorID, Repository: repo,
		Plan: plan, Roadmap: []milestone{target}, Anchor: repo.InitialTip,
		Delivery: &deliveryIntent{
			Candidate: candidate,
			Review:    leadTurn{Review: &review{Milestone: 1, Revision: 1, Verdict: "accept", Summary: "Synthetic verified review"}, Done: true},
			// This fixture represents a check receipt already persisted before the
			// crash. The test focuses on the publication-to-receipt boundary.
			Check: checks.Result{Passed: true, TreeID: candidate.Candidate, Command: "go test ./..."},
		},
	}
	engine := &Engine{cfg: Config{Store: db, Workspaces: git, ContextDir: root}, wake: make(chan struct{}, 1), active: map[string]context.CancelFunc{}}
	if err := engine.save(ctx, first, source.ID); err != nil {
		t.Fatal(err)
	}
	return engine, first, path
}

func TestRecoverPublishedMilestoneWritesOneDurableReceipt(t *testing.T) {
	ctx := t.Context()
	engine, first, path := checkedDelivery(t)
	db, git := engine.cfg.Store, engine.cfg.Workspaces
	repo, candidate := first.Repository, first.Delivery.Candidate
	channel := first.ChannelID
	published, err := git.Publish(ctx, repo, candidate)
	if err != nil || published.Status != workspace.Published {
		t.Fatalf("publish fixture: %+v %v", published, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	engine.cfg.Store = db
	for range 2 {
		loaded, err := engine.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		state := loaded[channel]
		if state == nil {
			t.Fatal("missing durable state")
		}
		if !state.Done {
			if err := engine.execute(ctx, state); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Replay the stale persisted intent once more as a crash at the next
	// boundary (after the receipt, before journal advancement).
	if err := engine.publish(ctx, first); err != nil {
		t.Fatal(err)
	}
	history, err := db.Messages(ctx, store.OperatorID, channel, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Kind != "delivery" || history[0].Card == nil ||
		history[0].Card.DeliveryCard == nil || !slices.Equal(history[0].Card.DeliveryCard.ChangedFiles, []string{"result.txt"}) {
		t.Fatalf("unexpected receipt history: %+v", history)
	}
	status, err := git.Recover(ctx, repo, candidate)
	if err != nil || status.Status != workspace.Published {
		t.Fatalf("recover: %+v %v", status, err)
	}
}

func TestQueuedInputOrPausedTargetCannotPublishCheckedDelivery(t *testing.T) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	msg, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "correction", ChannelID: state.ChannelID, Text: "Use a different output format."})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.publish(ctx, state); !errors.Is(err, errInputPending) {
		t.Fatalf("queued correction allowed publication: %v", err)
	}
	if err := engine.cfg.Store.MarkProjectInput(ctx, msg.ID); err != nil {
		t.Fatal(err)
	}
	state.Hold = "target"
	if err := engine.publish(ctx, state); err == nil {
		t.Fatal("held target allowed publication")
	}
	got, err := engine.cfg.Workspaces.Recover(ctx, state.Repository, state.Delivery.Candidate)
	if err != nil || got.Status != workspace.Ready {
		t.Fatalf("candidate moved despite publication gate: %+v %v", got, err)
	}
}

func TestExactControlPreemptsButOrdinaryMessageDoesNot(t *testing.T) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	active, cancel := context.WithCancel(ctx)
	defer cancel()
	engine.active[state.ChannelID] = cancel
	message := store.Message{ID: "operator-input", ChannelID: state.ChannelID, Author: store.Author{Kind: "operator"}, Text: "Please pause after delivery"}
	if err := engine.Submit(ctx, message); err != nil {
		t.Fatal(err)
	}
	if active.Err() != nil {
		t.Fatal("ordinary chat canceled active work")
	}
	message.Text = "/pause"
	persisted, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "pause", ChannelID: state.ChannelID, Text: message.Text})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Submit(ctx, persisted); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(active.Err(), context.Canceled) {
		t.Fatal("exact pause did not preempt active work")
	}
	if err := engine.handleControl(ctx, state, persisted, controlCommand(message.Text)); err != nil {
		t.Fatal(err)
	}
	loaded, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if restarted := loaded[state.ChannelID]; restarted.Control != "pause" || !restarted.Parked {
		t.Fatal("restart lost project pause")
	}
	later, stopLater := context.WithCancel(ctx)
	defer stopLater()
	engine.active[state.ChannelID] = stopLater
	if err := engine.Submit(ctx, persisted); err != nil {
		t.Fatal(err)
	}
	if later.Err() != nil {
		t.Fatal("HTTP retry for an already-handled pause canceled later work")
	}
}

func TestUnknownProviderTerminationSurvivesRestartAndCannotResume(t *testing.T) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	state.InFlight = map[string]string{"worker-run": "WorkerReport"}
	outcome := &modelOutcomeError{Outcome: runner.OutcomeDisconnected, Detail: "lost provider"}
	if err := engine.endTurn(ctx, state, "worker-run", outcome); err != nil {
		t.Fatal(err)
	}
	loaded, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restarted := loaded[state.ChannelID]
	if !unsafeOnRestart(restarted) || restarted.InFlight["worker-run"] != "WorkerReport" {
		t.Fatal("restart lost unknown worker ownership")
	}
	message, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "resume", ChannelID: state.ChannelID, Text: "/resume"})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.handleControl(ctx, restarted, message, "resume"); err != nil {
		t.Fatal(err)
	}
	if !restarted.Parked || restarted.Quarantine == "" {
		t.Fatal("resume cleared durable quarantine")
	}
	if err := engine.runParts(ctx, restarted, ""); err == nil {
		t.Fatal("quarantined attempt was reopened")
	}
}

func TestStartupAndCleanStopReconcileOnlySettledScratch(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	startup, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	shutdown, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	unconfirmed, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	state.Done = true
	state.Retained = []workspace.Worktree{unconfirmed}
	state.Cleanup = []workspace.Worktree{settled(startup, startup.Base)}
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- engine.Run(runCtx) }()
	var restarted *projectState
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		states, err := engine.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		restarted = states[state.ChannelID]
		if restarted != nil && len(restarted.Cleanup) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if restarted == nil || len(restarted.Cleanup) != 0 {
		t.Fatal("startup did not reconcile recorded cleanup")
	}
	if _, err := os.Stat(startup.Path); !os.IsNotExist(err) {
		t.Fatalf("verified startup worktree remains: %v", err)
	}
	restarted.Cleanup = []workspace.Worktree{settled(shutdown, shutdown.Base)}
	if err := engine.save(ctx, restarted, ""); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not complete clean shutdown")
	}
	if _, err := os.Stat(shutdown.Path); !os.IsNotExist(err) {
		t.Fatalf("verified shutdown worktree remains: %v", err)
	}
	if _, err := os.Stat(unconfirmed.Path); err != nil {
		t.Fatalf("unconfirmed worktree was removed: %v", err)
	}
	if _, err := os.Stat(state.Delivery.Candidate.Worktree.Path); err != nil {
		t.Fatalf("pending candidate was removed: %v", err)
	}
}

type rejectedBeforeSubmit struct{}

func (rejectedBeforeSubmit) Start(context.Context, runner.TurnOptions) (*runner.Turn, error) {
	return nil, errors.Join(runner.ErrTurnNotDispatched, errors.New("schema is incompatible with the installed provider"))
}

func (rejectedBeforeSubmit) Close(context.Context) error { return nil }

func TestKnownUnsubmittedTurnClearsInFlightWithoutQuarantine(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	state.Allowance = 6
	state.Turns = 2
	engine.schemas = map[string][]byte{"WorkerReport": []byte(`{"type":"object"}`)}
	var output workerReport
	err := engine.ask(t.Context(), rejectedBeforeSubmit{}, state, "WorkerReport", "pure preflight", &output)
	if !errors.Is(err, runner.ErrTurnNotDispatched) || !strings.Contains(err.Error(), "schema is incompatible") {
		t.Fatalf("preflight reason missing: %v", err)
	}
	states, err := engine.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := states[state.ChannelID]
	if got == nil || got.Quarantine != "" || len(got.InFlight) != 0 || got.Turns != 2 {
		t.Fatalf("known unsubmitted turn left uncertain durable state: %+v", got)
	}
}

type retainedCheckFixture struct {
	run func(checks.Request) (checks.Result, error)
}

func (f retainedCheckFixture) Run(_ context.Context, req checks.Request) (checks.Result, error) {
	return f.run(req)
}
func (retainedCheckFixture) Prepare(context.Context, checks.PrepareRequest) (checks.Result, error) {
	return checks.Result{}, errors.New("unexpected preparation")
}

func TestExplicitResumeValidatesRetainedPartBeforeWorker(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	state.Anchor = state.Delivery.Candidate.Tip
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Parked = true
	part := state.Plan.Parts[0]
	tree, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "retained.txt"), []byte("existing work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	head, err := git.Capture(ctx, tree, []string{"retained.txt"}, "Captured part")
	if err != nil {
		t.Fatal(err)
	}
	state.Attempts = map[string]workspace.Worktree{part.ID: tree}
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := engine.partProgress(ctx, state, part, "blocked", 1, "prior check failed", tree); err != nil {
		t.Fatal(err)
	}
	badExit := 1
	if err := engine.partCheck(ctx, state, part, "part", checks.Result{TreeID: head, Command: part.Check.Command, ExitCode: &badExit}, ""); err != nil {
		t.Fatal(err)
	}
	calls := 0
	engine.slots = make(chan struct{}, 1)
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		calls++
		if req.TreeID != head || req.Command != part.Check.Command || req.Worktree == tree.Path {
			t.Fatalf("recheck used wrong inputs: %+v", req)
		}
		content, err := os.ReadFile(filepath.Join(req.Worktree, "retained.txt"))
		if err != nil || string(content) != "existing work\n" {
			t.Fatalf("recheck lost captured work: %q, %v", content, err)
		}
		okExit := 0
		return checks.Result{TreeID: req.TreeID, Command: req.Command, Passed: true, ExitCode: &okExit}, nil
	}}
	if got := engine.recheckRetained(ctx, state, part, tree, head); got.err == nil || calls != 0 {
		t.Fatalf("candidate rechecked without explicit resume: %+v", got)
	}
	msg, err := engine.cfg.Store.Send(ctx, state.RequesterID, store.SendInput{
		ClientID: "authorize-recheck", ChannelID: state.ChannelID, Text: "/resume"})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.handleControl(ctx, state, msg, "resume"); err != nil {
		t.Fatal(err)
	}
	got := engine.recheckRetained(ctx, state, part, tree, head)
	if got.err != nil || got.commit != head || calls != 0 {
		t.Fatalf("expected trusted retained candidate without app check: %+v calls=%d", got, calls)
	}
	if again := engine.recheckRetained(ctx, state, part, tree, state.Anchor); again.err == nil {
		t.Fatal("mismatched candidate was accepted")
	}
}

func TestPreUpgradeNarrowDeliveryResumesOnlyWithVerifiedChecks(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	state.Anchor = state.Delivery.Candidate.Tip
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Plan.Parts = state.Plan.Parts[:1]
	state.Plan.Parts[0].Narrow = true
	tree, err := git.Prepare(ctx, state.Repository, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "narrow.txt"), []byte("bounded edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out := intake{Route: "new", Plan: &state.Plan}
	capture, err := engine.captureNarrow(ctx, tree, out, filepath.Join(t.TempDir(), "marker"))
	if err != nil {
		t.Fatal(err)
	}
	capture.SingleTurn = true
	state.Narrow, state.NarrowEvidence = capture, capture
	state.Attempts = map[string]workspace.Worktree{capture.PartID: tree}

	calls := 0
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		calls++
		b, err := os.ReadFile(filepath.Join(req.Worktree, "narrow.txt"))
		if err != nil || string(b) != "bounded edit\n" {
			t.Fatalf("checked wrong files: %q %v", b, err)
		}
		if _, err := os.Stat(filepath.Join(state.Repository.Folder, "narrow.txt")); !os.IsNotExist(err) {
			t.Fatal("published before authoritative checks completed")
		}
		exit := 0
		return checks.Result{TreeID: req.TreeID, Command: req.Command, Passed: true, ExitCode: &exit}, nil
	}}
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	// Build exactly the persisted intent written before the intake permission field existed.
	integration, err := git.Combine(ctx, state.Repository, capture.Commit)
	if err != nil {
		t.Fatal(err)
	}
	integrationCheck, err := engine.checkExact(ctx, state, integration.Commit, state.Plan.Parts[0].Check, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, state.Repository, state.Anchor, integration.Commit); err != nil {
		t.Fatal(err)
	}
	part := partReceipt{ID: capture.PartID, Attempt: capture.Tree, AttemptHead: capture.Commit, Integration: integration, Check: integrationCheck}
	state.Completed[capture.PartID] = part
	candidate, err := git.PrepareDelivery(ctx, state.Repository, state.Anchor, part.Integration.Commit, state.Plan.Milestone.Title)
	if err != nil {
		t.Fatal(err)
	}
	check, err := engine.checkExact(ctx, state, candidate.Candidate, state.Plan.Check, nil)
	if err != nil {
		t.Fatal(err)
	}
	state.Delivery = &deliveryIntent{NarrowVerified: true, Candidate: candidate, Review: leadTurn{Done: true}, Check: check}
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	loaded, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = loaded[state.ChannelID]
	matchingTree := state.Delivery.Check.TreeID
	state.Delivery.Check.TreeID = state.Anchor
	if err := engine.publish(ctx, state); err == nil {
		t.Fatal("resumed an old delivery with an unrelated check receipt")
	}
	state.Delivery.Check.TreeID = matchingTree
	if err := engine.executeMilestone(ctx, state); err != nil {
		t.Fatal(err)
	}
	if !state.Done || calls < 2 {
		t.Fatalf("narrow edit did not complete with authoritative checks: done=%v calls=%d", state.Done, calls)
	}
	b, err := os.ReadFile(filepath.Join(state.Repository.Folder, "narrow.txt"))
	if err != nil || string(b) != "bounded edit\n" {
		t.Fatalf("checked edit not published: %q %v", b, err)
	}
}

func TestLeadAndIntakeCannotOpenWritableChannels(t *testing.T) {
	engine := &Engine{}
	for _, role := range []string{"lead", "intake"} {
		if _, err := engine.open(t.Context(), t.TempDir(), role, "low", "", true); err == nil {
			t.Fatalf("%s opened a writable channel", role)
		}
	}
}

func TestCompletedProjectFollowUpKeepsPublicationAnchorAndStartsNewMilestone(t *testing.T) {
	_, state, _ := checkedDelivery(t)
	state.Anchor = "published-internal-tip"
	state.Done = true
	before := state.Plan
	number := len(state.Roadmap) + 1
	request := requirement{ID: "r-followup", Text: "Add a status flag."}
	follow := plan{
		Revision: before.Revision + 1, BasedOn: &before.Revision,
		Milestone: milestone{Number: number, Title: "Status", TryIt: "run status", Requirements: []string{request.ID}},
		Parts:     []partSpec{{ID: "p-status", Title: "Status", Goal: "Add a status flag", Requirements: []string{request.ID}, Check: checkSpec{Command: "go test ./...", Timeout: 30}}},
		Changes:   planChanges{Add: []string{"p-status"}}, Check: checkSpec{Command: "go test ./...", Timeout: 30},
	}
	if err := validatePlan(follow, &before, follow.Milestone); err != nil {
		t.Fatal(err)
	}
	applyFollowUpPlan(state, follow, request, true)
	if state.Done || state.Anchor != "published-internal-tip" || len(state.Roadmap) != number || state.Plan.Revision != follow.Revision || state.Turns != 0 || state.Allowance != 9 {
		t.Fatalf("completed roadmap was not safely extended: %+v", state)
	}
}

func TestBlockingQuestionKeepsCheckedCandidateUnpublishedAndAnswerClearsWait(t *testing.T) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	candidate := state.Delivery.Candidate.Candidate
	questions := []question{{Text: "Which output format should be used?", Blocking: true}}
	for range 2 {
		if err := engine.saveQuestions(ctx, state, questions, "checked-review"); err != nil {
			t.Fatal(err)
		}
	}
	if len(state.Questions) != 1 || !state.Parked {
		t.Fatalf("question was not recorded once as blocking: %+v", state.Questions)
	}
	if err := engine.publish(ctx, state); err == nil {
		t.Fatal("blocked question permitted local delivery")
	}
	state.Control = "pause" // An answer cannot override a separate explicit pause.
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	for id := range state.Questions {
		answer, err := engine.cfg.Store.QueueAnswer(ctx, store.OperatorID, id, "format-answer", "Use plain text", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.answer(ctx, state, answer); err != nil {
			t.Fatal(err)
		}
	}
	reloaded, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := reloaded[state.ChannelID]
	if hasOpenQuestion(s) || s.Control != "pause" || !s.Parked || s.Delivery.Candidate.Candidate != candidate ||
		len(s.Assumptions) != 1 || !strings.Contains(s.Assumptions[0], "Use plain text") {
		t.Fatalf("answer was not durably recorded while preserving the explicit pause: %+v", s)
	}
}

func TestProviderResetUsesOnlyReportedExhaustedWindow(t *testing.T) {
	now := time.Unix(100, 0)
	data := []byte(`{"rateLimits":{"primary":{"usedPercent":100,"resetsAt":120},"secondary":{"usedPercent":99,"resetsAt":999}}}`)
	if got := providerReset(data, now); !got.Equal(time.Unix(120, 0)) {
		t.Fatalf("reset time = %s", got)
	}
	if got := providerReset(data, time.Unix(125, 0)); !got.IsZero() {
		t.Fatalf("expired report should not schedule a wake: %s", got)
	}
}

func TestRevisionRebuildPreservesKeptPartAndDropsCanceledPart(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	git := engine.cfg.Workspaces
	firstTip := state.Delivery.Candidate.Tip
	state.Delivery = nil
	tree, err := git.Prepare(ctx, state.Repository, firstTip)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree.Path, "kept.txt"), []byte("kept\n"), 0600); err != nil {
		t.Fatal(err)
	}
	workerCommit, err := git.Capture(ctx, tree, []string{"kept.txt"}, "Kept part")
	if err != nil {
		t.Fatal(err)
	}
	second, err := git.Combine(ctx, state.Repository, workerCommit)
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Advance(ctx, state.Repository, firstTip, second.Commit); err != nil {
		t.Fatal(err)
	}
	kept := state.Plan.Parts[0]
	kept.ID = "p-kept"
	exit := 0
	state.Completed = map[string]partReceipt{
		"p-cancel": {ID: "p-cancel", Integration: workspace.Integration{Commit: firstTip, Worktree: workspace.Worktree{Base: state.Anchor}}},
		kept.ID: {ID: kept.ID, Integration: second, AttemptHead: workerCommit, WorkerObservedProof: true,
			Check: checks.Result{TreeID: workerCommit, Command: kept.Check.Command, Passed: true, ExitCode: &exit}},
	}
	next := state.Plan
	next.Revision++
	next.Parts = []partSpec{kept}
	next.Changes.Keep = []string{kept.ID}
	if err := engine.stageRevision(ctx, state, next); err == nil || !strings.Contains(err.Error(), "fresh worker proof") {
		t.Fatalf("single-part changed tree must require fresh proof: %v", err)
	}
	another := kept
	another.ID = "p-another"
	next.Parts = append(next.Parts, another)
	engine.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		t.Fatal("revision replay must not rerun part checks")
		return checks.Result{}, nil
	}}
	if err := engine.stageRevision(ctx, state, next); err != nil {
		t.Fatal(err)
	}
	applyRevision(state, next)
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	if tip, err := git.InternalTip(ctx, state.Repository); err != nil || tip != second.Commit {
		t.Fatalf("revision changed Git before the durable plan: %s %v", tip, err)
	}
	states, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = states[state.ChannelID]
	if err := engine.finishRevision(ctx, state); err != nil {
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

func TestPrivateWorkerMessagesDoNotEnterSharedPromptContext(t *testing.T) {
	ctx := t.Context()
	engine, state, _ := checkedDelivery(t)
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	part := state.Plan.Parts[0]
	id := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID)
	author := store.Author{ID: "worker:" + id, Name: "Worker", Kind: "worker"}
	if err := engine.cfg.Store.UpdateMember(ctx, store.OperatorID, store.Member{
		ID: author.ID, ProjectID: state.ProjectID, Name: author.Name, Kind: author.Kind, State: "idle",
	}); err != nil {
		t.Fatal(err)
	}
	dm, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "private-message", ChannelID: state.ChannelID, TargetMemberID: author.ID, Text: "Private routing fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.cfg.Store.SendTargetedMessage(ctx, store.OperatorID, store.TargetedMessageInput{
		ProjectID: state.ProjectID, SourceMessageID: dm.ID, Text: "Private reply fixture", Author: author,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "public-message", ChannelID: state.ChannelID, Text: "Shared routing fixture",
	}); err != nil {
		t.Fatal(err)
	}
	packet, err := engine.contextPacket(ctx, state, state.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(packet)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "Shared routing fixture") || strings.Contains(string(content), "Private routing fixture") ||
		strings.Contains(string(content), "Private reply fixture") || workerTarget(dm) != id {
		t.Fatal("a private operator message or reply crossed into the shared prompt context")
	}
}

func TestAcceptedWaveCorrectionInterruptsOnlyAffectedPartAndNeedsNoNewLeadOnReplay(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Delivery = nil
	state.Anchor, _ = engine.cfg.Workspaces.InternalTip(ctx, state.Repository)
	state.Completed = map[string]partReceipt{}
	old, kept := state.Plan.Parts[0], state.Plan.Parts[1]
	old.ID, kept.ID = "p-old", "p-keep"
	state.Plan.Parts = []partSpec{old, kept}
	message, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "wave-correction", ChannelID: state.ChannelID, Text: "Change the first part only.",
	})
	if err != nil {
		t.Fatal(err)
	}
	next := state.Plan
	next.Revision++
	next.BasedOn = &state.Plan.Revision
	replacement := old
	replacement.Goal = "Correct the first part"
	next.Parts = []partSpec{replacement, kept}
	next.Changes = planChanges{Cancel: []string{old.ID}, Add: []string{replacement.ID}, Keep: []string{kept.ID}}
	if err := validatePlan(next, &state.Plan, state.Roadmap[0]); err != nil {
		t.Fatal(err)
	}
	state.WaveUpdate = &waveUpdate{MessageID: message.ID, Revision: state.Plan.Revision, Output: leadTurn{Plan: &next}}
	if err := engine.save(ctx, state, ""); err != nil {
		t.Fatal(err)
	}
	restart, err := engine.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state = restart[state.ChannelID]
	affected, stopAffected := context.WithCancel(ctx)
	unaffected, stopUnaffected := context.WithCancel(ctx)
	defer stopAffected()
	defer stopUnaffected()
	state.WaveUpdate.interruptAffected(map[string]context.CancelFunc{old.ID: stopAffected, kept.ID: stopUnaffected})
	if !errors.Is(affected.Err(), context.Canceled) || unaffected.Err() != nil {
		t.Fatal("cancelled the wrong set of active attempts")
	}
	if err := engine.finishWaveUpdate(ctx, state); err != nil {
		t.Fatal(err)
	}
	pending, err := engine.cfg.Store.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 0 || state.WaveUpdate != nil || state.Plan.Revision != next.Revision ||
		state.Plan.Parts[0].Goal != replacement.Goal || state.Plan.Parts[1].Goal != kept.Goal {
		t.Fatal("saved correction did not replay or preserve unaffected work")
	}
}

func TestDeliveredProjectPinsSkillVersionsAndReplaysLearningCommit(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	library, err := skills.Open(ctx, t.TempDir(), engine.cfg.Store, embedded)
	if err != nil {
		t.Fatal(err)
	}
	engine.cfg.Skills = library
	part := state.Plan.Parts[0]
	part.Skills = []string{"check-commands"}
	part.NewSkill = &skillDraft{Name: "plain-text-fixture", Description: "When adding plain text exports", Body: "Check the exact newline at the end."}
	if err := engine.pinPartSkills(ctx, state, part); err != nil {
		t.Fatal(err)
	}
	chosen := state.PartSkills[part.ID]
	draftIndex := slices.IndexFunc(chosen, func(selected skills.Selection) bool { return selected.Name == part.NewSkill.Name })
	if draftIndex < 0 || !slices.ContainsFunc(chosen, func(selected skills.Selection) bool { return selected.Name == "check-commands" }) {
		t.Fatalf("plan did not pin the selected and newly created skills: %+v", chosen)
	}
	draft := chosen[draftIndex]
	readPath, err := filepath.EvalSymlinks(draft.Path)
	if err != nil {
		t.Fatal(err)
	}
	engine.recordSkillOutcome(ctx, state, partResult{
		part: part, tree: workspace.Worktree{Path: "test-attempt"}, attempt: 1,
		check: checks.Result{TreeID: state.Delivery.Candidate.Candidate, Passed: true},
	}, []string{readPath, filepath.Join(t.TempDir(), "SKILL.md")})
	overview, err := engine.cfg.Store.Skills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	draftStatus := slices.IndexFunc(overview.Skills, func(item store.SkillStatus) bool { return item.ID == draft.ID })
	siblingStatus := slices.IndexFunc(overview.Skills, func(item store.SkillStatus) bool { return item.Name == "check-commands" })
	if draftStatus < 0 || !slices.Equal(overview.Skills[draftStatus].ObservedFiles, []string{"SKILL.md"}) ||
		overview.Skills[draftStatus].State != "active" || siblingStatus < 0 || len(overview.Skills[siblingStatus].ObservedFiles) > 0 {
		t.Fatal("skill read evidence did not match only its assigned version path")
	}
	state.LearningEvidence = []learningFailure{{Part: part.ID, Command: "go test ./...", Stderr: "Expected exactly one trailing newline", Behavioral: true}}
	commit := state.Delivery.Candidate.Candidate
	if err := engine.publish(ctx, state); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(engine.learningRoot(), safeID(state.ProjectID+":"+commit), "job.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var job learningJob
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	if len(job.Snapshot.Parts) == 0 || len(job.Snapshot.Parts[0].Skills) != len(chosen) || job.Snapshot.Parts[0].Skills[draftIndex].Version != chosen[draftIndex].Version {
		t.Fatal("delivered milestone did not queue its real pinned skill versions")
	}
	// Replay a validated result already saved before a process shut down.
	job.Result = &learningTurn{Edits: []learningEdit{{Name: part.NewSkill.Name, Body: "Require one trailing newline in exports.", Reason: "The export check needs an exact file boundary."}}}
	if err := saveLearning(path, job); err != nil {
		t.Fatal(err)
	}
	if err := engine.learn(ctx, path, &job); err != nil {
		t.Fatal(err)
	}
	current, err := library.Resolve(ctx, []string{part.NewSkill.Name})
	if err != nil || len(current) != 1 || current[0].Version == chosen[draftIndex].Version {
		t.Fatalf("learning did not update the actual library: %+v %v", current, err)
	}
	if body, err := os.ReadFile(chosen[draftIndex].Path); err != nil || !strings.Contains(string(body), "Check the exact newline") {
		t.Fatalf("learning mutated the pinned prior version: %q %v", body, err)
	}
}

func TestEngineActivityKeepsOtherWorkerVisibleAndClearsThread(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	part := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[0].ID)
	thread := "thread:" + part
	_, clearOne := engine.activity(ctx, "Worker", "Worker editing files", state.ChannelID, thread)
	defer clearOne()
	_, clearTwo := engine.activity(ctx, "Worker", "Worker running tests", state.ChannelID)
	defer clearTwo()
	clearOne()
	snapshot, err := engine.cfg.Store.Snapshot(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Activity[thread] != "" || snapshot.Activity[state.ChannelID] != "Worker running tests" {
		t.Fatalf("unexpected activity after one worker finished: %+v", snapshot.Activity)
	}
	clearTwo()
	snapshot, err = engine.cfg.Store.Snapshot(ctx, store.OperatorID)
	if err != nil || snapshot.Activity[state.ChannelID] != "" {
		t.Fatalf("worker activity remained after both finished: %+v %v", snapshot.Activity, err)
	}
}

func TestShopFolderChoiceCreatesProjectWithoutAnotherModelTurn(t *testing.T) {
	engine, _, _ := checkedDelivery(t)
	ctx := t.Context()
	canonical, err := filepath.EvalSymlinks(engine.cfg.ContextDir)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(canonical, "operator-projects")
	if _, err := engine.cfg.Store.UpdateSettings(ctx, store.OperatorID, store.SettingsPatch{ProjectsDir: &parent}); err != nil {
		t.Fatal(err)
	}
	source, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "choose-folder-source", ChannelID: store.ShopID, Text: "Build a grocery list",
	})
	if err != nil {
		t.Fatal(err)
	}
	p, m := initialPlan()
	name, brief := "My Grocery List", "An offline list"
	staged := provisioning{Intake: intake{Route: "new", Name: &name, Brief: &brief, Plan: &p, Milestones: []milestone{m}}}
	pending := filepath.Join(engine.cfg.ContextDir, "intake-"+safeID(source.ID)+".json")
	if err := engine.askProjectFolder(ctx, source, pending, staged); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(parent, "my-grocery-list")
	if _, err := os.Lstat(folder); !os.IsNotExist(err) {
		t.Fatal("Shop created the project before the operator chose the folder")
	}
	cards, err := engine.cfg.Store.OpenQuestions(ctx, store.OperatorID, store.ShopID)
	if err != nil || len(cards) != 1 {
		t.Fatalf("expected one durable folder question: %v", err)
	}
	answer, err := engine.cfg.Store.QueueAnswer(ctx, store.OperatorID, cards[0].ID, "choose-default", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.answerProjectFolder(ctx, answer, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(folder, ".git")); err != nil {
		t.Fatalf("the answer did not create the configured project folder: %v", err)
	}
	pendingInputs, err := engine.cfg.Store.PendingProjectInputs(ctx)
	if err != nil || len(pendingInputs) != 0 {
		t.Fatalf("source request and answer did not settle: %v", err)
	}
}

type failingPreparation struct {
	prepared []string
	checked  bool
}

func (f *failingPreparation) Prepare(_ context.Context, req checks.PrepareRequest) (checks.Result, error) {
	f.prepared = append(f.prepared, req.Recipe)
	return checks.Result{Passed: false, Stderr: "fixture preparation failed"}, nil
}

func (f *failingPreparation) Run(context.Context, checks.Request) (checks.Result, error) {
	f.checked = true
	return checks.Result{}, nil
}

func TestExactChecksStopWhenFrozenDependencyPreparationFails(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	executor := &failingPreparation{}
	engine.cfg.Checks = executor
	recipe := "npm-install"
	_, err := engine.checkExact(t.Context(), state, state.Delivery.Candidate.Candidate,
		checkSpec{Command: "node --test", Timeout: 30}, []*string{&recipe})
	var failure *mechanicalFailure
	if !errors.As(err, &failure) || executor.checked || !slices.Equal(executor.prepared, []string{"npm-ci"}) {
		t.Fatalf("dependency failure did not stop the frozen-tree check: preparations=%v checkStarted=%v err=%v",
			executor.prepared, executor.checked, err)
	}
}

func TestSkillInvocationKeepsItsVersionAndUsesQuotedMessage(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	library, err := skills.Open(ctx, t.TempDir(), engine.cfg.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.cfg.Skills = library
	pin, err := library.Create(ctx, skills.Draft{
		Name: "check-wording", Description: "Explain the selected text", Body: "Explain the visible result.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := library.RecordUse(ctx, skills.Use{ID: pin.ID, Version: pin.Version, AttemptID: "promote-invocation-fixture", FirstTryPass: true, ObservedFiles: []string{"SKILL.md"}}); err != nil {
		t.Fatal(err)
	}
	quote, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "skill-quote", ChannelID: state.ChannelID, Text: "Explain the whole quoted sentence.",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := engine.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "skill-invocation", ChannelID: state.ChannelID, ReplyTo: quote.ID, Skill: pin.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	newer, err := library.ApplyLearning(ctx, skills.Learning{
		ID: pin.ID, BaseVersion: pin.Version, Body: "Use a different explanation.",
	})
	if err != nil || newer.Version == pin.Version {
		t.Fatalf("fixture did not create a replacement version: %v", err)
	}
	picks, prompt, err := engine.invocation(ctx, msg)
	if err != nil || len(picks) != 1 || picks[0].Version != pin.Version ||
		!strings.Contains(prompt, quote.Text) || !strings.Contains(prompt, pin.Path) {
		t.Fatalf("invocation lost its quoted material or original pin: %v", err)
	}
	msg.ReplyTo = nil
	_, prompt, err = engine.invocation(ctx, msg)
	if err != nil || !strings.Contains(prompt, "current project") || !strings.Contains(prompt, pin.Version) {
		t.Fatalf("bare skill did not use the project and pinned version: %v", err)
	}
	msg.ChannelID = store.ShopID
	if _, _, err := engine.invocation(ctx, msg); err == nil {
		t.Fatal("a bare Shop skill without a topic should ask for one")
	}
	msg.Text = "/resume"
	if messageControl(msg) != "" {
		t.Fatal("skill arguments were interpreted as an app control")
	}
}

type policyFixtureRunner struct {
	opens    []runner.SessionOptions
	turns    []runner.TurnOptions
	response string
	calls    int
}

func (r *policyFixtureRunner) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	r.opens = append(r.opens, opts)
	return policyFixtureChannel{runner: r}, nil
}

func (r *policyFixtureRunner) Close() error { return nil }

type policyFixtureChannel struct{ runner *policyFixtureRunner }

func (c policyFixtureChannel) Start(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
	c.runner.calls++
	c.runner.turns = append(c.runner.turns, turn)
	events := make(chan runner.Event, 2)
	response := c.runner.response
	if response == "" {
		response = `{"replies":[],"questions":[],"assumptions_changed":[],"review":null,"plan":null,"done":false}`
	}
	events <- runner.Event{Kind: runner.EventFinal, Data: []byte(response)}
	events <- runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeCompleted}
	close(events)
	return &runner.Turn{Events: events}, nil
}

func (policyFixtureChannel) Close(context.Context) error { return nil }

func TestStaleLeadChannelReopensOnceWithoutChargingRejectedTurn(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	backend := &policyFixtureRunner{}
	effort := "high"
	router := &runner.Router{
		Providers: map[string]runner.Runner{"codex": backend},
		Resolve: func(_ context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
			opts.Provider, opts.Model, opts.Effort = "codex", "fixture", effort
			return opts, nil
		},
		Validate: func(_ context.Context, opts runner.SessionOptions) error {
			if opts.Effort != effort {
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
	var response leadTurn
	if err := engine.askLead(ctx, channel, state, "Reviewing", "Read the checked candidate", &response, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if backend.calls != 1 || len(backend.opens) != 2 || backend.opens[1].Effort != "low" ||
		backend.opens[1].WritableRoot != "" || !slices.Equal(backend.opens[1].ReadRoots, []string{root}) ||
		state.Turns != 3 || len(state.InFlight) != 0 || state.Quarantine != "" || engine.leads[state.ProjectID] != nil {
		t.Fatalf("reopened choice or durable turn accounting incorrect: paid=%d opens=%d turns=%d", backend.calls, len(backend.opens), state.Turns)
	}
}

func TestQueuedPrivateMentionDoesNotReopenFinishedWorker(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	db := engine.cfg.Store
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	part := state.Plan.Parts[0]
	partID := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID)
	if _, err := db.StartPartWorker(ctx, store.OperatorID, state.ProjectID, partID, "codex", "fixture"); err != nil {
		t.Fatal(err)
	}
	input := store.SendInput{
		ClientID: "mention-before-finish", ChannelID: state.ChannelID,
		TargetMemberID: "worker:" + partID, Text: "Private remark about this task",
	}
	saved, err := db.Send(ctx, store.OperatorID, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishPartWorker(ctx, store.OperatorID, state.ProjectID, partID); err != nil {
		t.Fatal(err)
	}
	input.ClientID = "mention-after-finish"
	if _, err := db.Send(ctx, store.OperatorID, input); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("new stale worker mention was accepted: %v", err)
	}

	// Process the already accepted message with no runner configured. The work
	// can close between the send and outbox processing, even before Git merges it.
	if err := engine.routeProjectMessage(ctx, state, saved); err != nil {
		t.Fatal(err)
	}
	pending, err := db.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("accepted command was left pending: %v", err)
	}
	messages, err := db.Messages(ctx, store.OperatorID, state.ChannelID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.Author.Kind == "app" && strings.Contains(message.Text, saved.Text) {
			t.Fatal("app notice copied private message content")
		}
	}
}

func TestWorkerChatterOnlyPublishesPlainThrottledProgress(t *testing.T) {
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Plan.Parts[0].Title = "Show the ratio"
	state.Plan.Parts[1].Title = "Add a reset button"
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	part := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[0].ID)
	worker := &workerChatter{engine: engine, state: state, part: part, mode: "chatty",
		author: store.Author{ID: "worker:" + part, Name: "Worker 1", Kind: "worker"}}
	worker.progress(ctx, "npm test in /private/tmp/check")
	worker.progress(ctx, "I emailed person@example.test.")
	worker.progress(ctx, "The access code is 492186.")
	worker.progress(ctx, "I checked those credentials.")
	worker.progress(ctx, "I’ll read the project brief and use the TDD and behavior-testing skills to check the calculator’s input and display before implementing it.")
	worker.progress(ctx, "The list now keeps its order.")
	worker.progress(ctx, "A second update should wait.")
	worker.last = time.Now().Add(-3 * time.Minute)
	worker.progress(ctx, "The list now keeps its original order.")
	secondPart := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[1].ID)
	otherWorker := &workerChatter{engine: engine, state: state, part: secondPart, mode: "chatty",
		author: store.Author{ID: "worker:" + secondPart, Name: "Worker 2", Kind: "worker"}}
	otherWorker.progress(ctx, "The list now keeps its original order.")
	worker.muted.Store(true)
	worker.progress(ctx, "A private instruction should never appear.")
	worker.muted.Store(false)
	worker.mode = "handoffs"
	worker.progress(ctx, "Hand-offs only should not include progress.")
	messages, err := engine.cfg.Store.Messages(ctx, store.OperatorID, state.ChannelID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, message := range messages {
		if message.Author.Kind != "worker" {
			continue
		}
		count++
		if message.Author.Name != "Worker 1" || message.Text != "The list now keeps its order." ||
			message.ProjectChannelID != "thread:"+part {
			t.Fatalf("unexpected worker progress projection: %+v", message)
		}
	}
	if count != 1 {
		t.Fatalf("got %d worker progress rows, want 1", count)
	}
	engine.workerSettled(ctx, state, part, worker.author, "Everything works now.", false, state.Plan.Revision)
	engine.workerSettled(ctx, state, part, worker.author, "", true, state.Plan.Revision)
	engine.workerSettled(ctx, state, part, worker.author,
		"The ratio now updates as you type!\nnpm test printed output to /private/tmp/check.",
		true, state.Plan.Revision+1)
	other := state.Plan.Parts[1]
	otherID := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, other.ID)
	engine.workerSettled(ctx, state, otherID, store.Author{ID: "worker:" + otherID, Name: "Worker 2", Kind: "worker"},
		"", true, state.Plan.Revision)
	messages, err = engine.cfg.Store.Messages(ctx, store.OperatorID, state.ChannelID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundFailure := false
	completed := map[string]bool{}
	for _, message := range messages {
		if message.Text == "Everything works now." {
			t.Fatal("a failed check projected a success-sounding summary")
		}
		foundFailure = foundFailure || message.Text == "I couldn’t finish this part yet."
		completed[message.Text] = true
	}
	for _, spec := range state.Plan.Parts {
		if !completed["I finished “"+spec.Title+"” and its checks passed."] {
			t.Fatalf("successful fallback did not identify %q", spec.Title)
		}
	}
	if !foundFailure {
		t.Fatal("failed work did not project neutral fixed wording")
	}
	if !completed["The ratio now updates as you type!"] {
		t.Fatal("safe final sentence was lost with its technical tail")
	}
	for text := range completed {
		if strings.Contains(text, "/private/tmp/check") {
			t.Fatal("technical tail leaked into project chatter")
		}
	}
}

func TestStatusReadsWaitingProjectWithoutChangingWork(t *testing.T) {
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
	db := engine.cfg.Store
	if err := engine.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	_, err = db.SaveQuestion(ctx, store.OperatorID, store.QuestionInput{
		ChannelID: state.ChannelID, ClientID: "status-question", Question: "Which output format should we use?", Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	part := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[0].ID)
	exit := 1
	if err := db.RecordPartCheck(ctx, store.OperatorID, store.PartCheckInput{
		ProjectID: state.ProjectID, PartID: part, ReceiptID: "status-check", Stage: "Part check",
		Check: store.CheckSummary{Command: "go test ./...", ExitCode: &exit},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveDelivery(ctx, store.OperatorID, store.DeliveryInput{
		ProjectID: state.ProjectID, ChannelID: state.ChannelID, RequesterID: store.OperatorID,
		Folder: state.Repository.Folder, Commit: state.Delivery.Candidate.Candidate,
		Title: "Verified earlier delivery", Text: "The earlier milestone works.", Milestone: 1, Total: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.progress(ctx, state, "waiting", "Waiting for your answer"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 205; i++ {
		clientID := fmt.Sprintf("status-history-%d", i)
		if _, err := db.SendAppMessage(ctx, store.OperatorID, store.AppMessageInput{
			ChannelID: state.ChannelID, ClientID: clientID, Text: "Subsequent project activity.",
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.SendPartMessage(ctx, store.OperatorID, store.PartMessageInput{
			ProjectID: state.ProjectID, PartID: part, ClientID: clientID, Text: "Subsequent part activity.",
			Author: store.Author{ID: "worker:" + part, Name: "Worker 1", Kind: "worker"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if isStatus(store.Message{Skill: "status", SkillID: "custom-status", SkillVersion: "custom-version"}) {
		t.Fatal("a custom skill named status took the house status route")
	}
	message, err := db.Send(ctx, store.OperatorID, store.SendInput{ClientID: "status-request", ChannelID: state.ChannelID, Skill: "status"})
	if err != nil {
		t.Fatal(err)
	}
	backend := &policyFixtureRunner{response: `{"replies":[{"text":"The first check failed, and we’re waiting on the output format."}],"questions":[],"assumptions_changed":[],"review":null,"plan":null,"done":false}`}
	engine.cfg.Runner = backend
	state.Control, state.Parked, state.Turns = "pause", true, 2
	if err := engine.projectStatus(ctx, state, message); err != nil {
		t.Fatal(err)
	}
	if backend.calls != 1 || len(backend.opens) != 1 || backend.opens[0].WritableRoot != "" ||
		backend.opens[0].Role != "lead" || !backend.opens[0].ReplyOnly || state.Control != "pause" ||
		state.Turns != 2 || !state.Parked {
		t.Fatal("status dispatched work or changed the project")
	}
	prompt := backend.turns[0].Input
	if !strings.Contains(prompt, "Which output format should we use?") || !strings.Contains(prompt, `"Check":"failed"`) ||
		!strings.Contains(prompt, state.Plan.Parts[0].Goal) || !strings.Contains(prompt, `"LatestDelivery":"Verified earlier delivery"`) ||
		strings.Contains(prompt, "Subsequent") || !strings.Contains(prompt, "status") {
		t.Fatalf("status reply missed durable facts: %s", prompt)
	}
	pending, err := db.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("status input did not settle: %v", err)
	}
	workerName, err := db.StartPartWorker(ctx, store.OperatorID, state.ProjectID, part, "", "")
	if err != nil {
		t.Fatal(err)
	}
	target := "worker:" + part
	tagged, err := db.Send(ctx, store.OperatorID, store.SendInput{
		ClientID: "tagged-status", ChannelID: state.ChannelID, Skill: "status", TargetMemberID: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	backend.response = `{"status":"done","summary":"My part is in progress.","prepare":null,"blocker":null}`
	if err := engine.projectStatus(ctx, state, tagged); err != nil {
		t.Fatal(err)
	}
	if len(backend.opens) != 2 || backend.opens[1].Role != "worker" || backend.opens[1].WritableRoot != "" ||
		!backend.opens[1].ReplyOnly || state.Turns != 2 {
		t.Fatal("tagged status launched a working session or spent a project turn")
	}
	view, err := db.Snapshot(ctx, store.OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	for _, reply := range view.Messages[state.ChannelID] {
		if reply.Author.ID == target && reply.Text == "My part is in progress." &&
			reply.Author.Name == workerName && reply.TargetMemberID == target && reply.ReplyTo != nil && reply.ReplyTo.MessageID == tagged.ID {
			return
		}
	}
	t.Fatal("status reply did not preserve the tagged private worker identity")
}
