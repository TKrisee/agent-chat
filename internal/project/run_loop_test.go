package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// While a worker runs, /status is answered beside the work, and /stop then
// preempts the work and stops the project.
func TestRunLoopAnswersStatusWhileBusyAndStopPreempts(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Attempts = map[string]workspace.Worktree{}
	state.Allowance = 10
	e.cfg.Skills = seedSkills(t)
	e.cfg.WorkerLimit = 1
	e.slots = make(chan struct{}, 1)
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	// Every worker session is held open until its context ends; every other
	// session answers with reply.
	started := make(chan struct{}, 4)
	reply := &policyFixtureRunner{response: `{"answer":"One part is being built."}`}
	busyWorker := scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role == "worker" && !opts.ReplyOnly {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return reply.Open(ctx, opts)
	})
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": busyWorker}}
	ctx = runEngine(t, e)
	select {
	case <-started:
	case <-ctx.Done():
		messages, _ := e.cfg.Store.FilterMessages(t.Context(), state.ChannelID, "", false, 0, 50)
		for _, m := range messages {
			t.Log(m.Author.Kind, m.Text, m.Detail)
		}
		t.Fatalf("the worker did not start: %d opens", len(reply.opens))
	}
	db := e.cfg.Store
	await := func(what string, done func([]store.Message) bool) {
		t.Helper()
		for ctx.Err() == nil {
			messages, err := db.FilterMessages(ctx, state.ChannelID, "", false, 0, 50)
			if err == nil && done(messages) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	status, err := db.Send(ctx, store.SendInput{ClientID: "busy-status", ChannelID: state.ChannelID, Skill: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Submit(ctx, status); err != nil {
		t.Fatal(err)
	}
	await("the status reply", func(messages []store.Message) bool {
		return slices.ContainsFunc(messages, func(m store.Message) bool {
			return m.Author.Kind == "lead" && m.Text == "One part is being built."
		})
	})
	e.activeMu.Lock()
	working := e.active[state.ChannelID] != nil
	e.activeMu.Unlock()
	if !working {
		t.Fatal("the status reply stopped the running work")
	}
	stop, err := db.QueueControl(ctx, state.ProjectID, "busy-stop", "stop")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Submit(ctx, stop); err != nil {
		t.Fatal(err)
	}
	await("the stop", func(messages []store.Message) bool {
		return slices.ContainsFunc(messages, func(m store.Message) bool { return strings.HasPrefix(m.Text, "Project stopped.") })
	})
	if control := loadState(t, e, state.ChannelID).Control; control != "stop" {
		t.Fatalf("the stop was not saved: %q", control)
	}
}

// Pause lets the running worker turn finish and keeps its result. The part
// that waits for the worker slot and the Lead's review start only on Resume.
func TestPauseLetsTheRunningTurnFinishAndResumeContinues(t *testing.T) {
	t.Parallel()
	p := newAnyRemoteProject(t, false, nil)
	ctx := t.Context()
	second := p.state.Plan.Parts[0]
	second.ID = "p-second"
	p.state.Plan.Parts = append(p.state.Plan.Parts, second)
	for i := range p.state.Plan.Parts {
		p.state.Plan.Parts[i].Check.Command = "test -s " + p.state.Plan.Parts[i].ID + ".txt"
	}
	if err := p.engine.save(ctx, p.state); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}, 2), make(chan struct{})
	var workers, leads atomic.Int32
	provider := scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role != "worker" {
			leads.Add(1)
			return p.fake.Open(ctx, opts)
		}
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			workers.Add(1)
			started <- struct{}{}
			<-release
			id := "p-second"
			if !strings.Contains(turn.Input, "Your part is p-second ") {
				id = "p-main"
			}
			if err := os.WriteFile(filepath.Join(opts.CWD, id+".txt"), []byte("done\n"), 0600); err != nil {
				return nil, err
			}
			if err := callRunCheck(ctx); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "Wrote " + id})
		}), nil
	})
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": provider}}
	p.engine.wake, p.engine.active = make(chan struct{}, 1), map[string]func(string){}
	ctx = runEngine(t, p.engine)
	press := func(action string) {
		t.Helper()
		message, err := p.db.QueueControl(ctx, p.state.ProjectID, action, action)
		if err == nil {
			err = p.engine.Submit(ctx, message)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	await := func(what string, done func(*projectState) bool) *projectState {
		t.Helper()
		for ctx.Err() == nil {
			if states, err := p.engine.load(ctx); err == nil && done(states[p.state.ChannelID]) {
				return states[p.state.ChannelID]
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s\n%s", what, p.chat(t))
		return nil
	}

	<-started
	press("pause")
	await("the pause", func(s *projectState) bool { return s.Control == "pause" })
	close(release)
	paused := await("the running part", func(s *projectState) bool { return len(s.Completed) != 0 })
	if len(paused.Completed) != 1 || workers.Load() != 1 || leads.Load() != 0 || paused.Repairs != 0 {
		t.Fatalf("Pause kept %d finished parts after %d worker and %d Lead turns, with %d repairs", len(paused.Completed), workers.Load(), leads.Load(), paused.Repairs)
	}
	press("resume")
	await("the delivery", func(s *projectState) bool { return s.Done })
	if workers.Load() != 2 || leads.Load() != 1 {
		t.Fatalf("Resume needed %d worker and %d Lead turns in all", workers.Load(), leads.Load())
	}
}

// pausableParts is a project of these parts whose workers run at once, each as
// work says, and write the file that their check asks for.
func pausableParts(t *testing.T, workers int, work func(id string) error, ids ...string) anyRemoteProject {
	t.Helper()
	p := newAnyRemoteProject(t, false, nil)
	first := p.state.Plan.Parts[0]
	p.state.Plan.Parts = nil
	for _, id := range ids {
		id, after, _ := strings.Cut(id, " after ")
		part := first
		part.ID, part.Check.Command, part.Dependencies = id, "test -s "+id+".txt", nil
		if after != "" {
			part.Dependencies = []string{after}
		}
		p.state.Plan.Parts = append(p.state.Plan.Parts, part)
	}
	if err := errors.Join(p.engine.projectPlan(t.Context(), p.state), p.engine.save(t.Context(), p.state)); err != nil {
		t.Fatal(err)
	}
	p.engine.cfg.WorkerLimit, p.engine.slots = workers, make(chan struct{}, workers)
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role != "worker" {
			return p.fake.Open(ctx, opts)
		}
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			_, rest, _ := strings.Cut(turn.Input, "Your part is ")
			id, _, _ := strings.Cut(rest, " ")
			if err := work(id); err != nil {
				return nil, err
			}
			if err := errors.Join(os.WriteFile(filepath.Join(opts.CWD, id+".txt"), []byte("done\n"), 0o600), callRunCheck(ctx)); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "Wrote " + id})
		}), nil
	})}}
	return p
}

// Whoever still works through a pause keeps nobody waiting after it.
func TestResumeFillsTheFreePlacesBesideAWorkerThatIsStillAtIt(t *testing.T) {
	t.Parallel()
	started := map[string]chan struct{}{"p-long": make(chan struct{}), "p-short": make(chan struct{}), "p-next": make(chan struct{})}
	long, short := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(long) })
	defer finish()
	p := pausableParts(t, 2, func(id string) error {
		close(started[id])
		switch id {
		case "p-long":
			<-long
		case "p-short":
			<-short
		}
		return nil
	}, "p-long", "p-short", "p-next after p-short")
	ctx := runEngine(t, p.engine)
	press := func(action string) {
		t.Helper()
		message, err := p.db.QueueControl(ctx, p.state.ProjectID, action, action)
		if err = errors.Join(err, p.engine.Submit(ctx, message)); err != nil {
			t.Fatal(err)
		}
	}
	<-started["p-long"]
	<-started["p-short"]
	press("pause")
	waitFor(t, "the pause", func() bool { return loadState(t, p.engine, p.state.ChannelID).Control == "pause" })
	close(short)
	waitFor(t, "the short part", func() bool { return len(loadState(t, p.engine, p.state.ChannelID).Completed) == 1 })
	select {
	case <-started["p-next"]:
		t.Fatal("a part started during the pause")
	default:
	}
	press("resume")
	select {
	case <-started["p-next"]:
	case <-ctx.Done():
		t.Fatal("the free place stayed empty until the long part was done")
	}
	finish()
	waitFor(t, "the delivery", func() bool { return loadState(t, p.engine, p.state.ChannelID).Done })
}

// The third failure in a row pauses the project, also for a part that waits
// for a free place.
func TestNothingStartsAfterTheFailureThatPauses(t *testing.T) {
	t.Parallel()
	var workers atomic.Int32
	p := pausableParts(t, 1, func(string) error {
		workers.Add(1)
		return errors.New("the compiler is broken")
	}, "p-one", "p-two", "p-three")
	p.state.Failures = 2
	if err := p.engine.runParts(t.Context(), p.state, "context"); err != nil || !p.state.paused() || workers.Load() != 1 {
		t.Fatalf("%d workers started, paused %v: %v", workers.Load(), p.state.paused(), err)
	}
}

// So does the third failure while a card is open: the whole project waits for
// its answer then, whoever else asks for the same.
func TestNothingStartsAfterTheThirdFailureBesideAnOpenCard(t *testing.T) {
	t.Parallel()
	ctx, need := t.Context(), &accessNeed{access: "home_folder", role: "worker"}
	var workers atomic.Int32
	p := pausableParts(t, 1, func(string) error {
		if workers.Add(1) == 1 {
			return need
		}
		return errors.New("the compiler is broken")
	}, "p-one", "p-two", "p-three")
	p.state.Failures = 2
	if err := p.engine.runParts(ctx, p.state, "context"); err != nil || !p.state.Wait.asks() || workers.Load() != 2 {
		t.Fatalf("%d workers started, waiting for %+v: %v", workers.Load(), p.state.Wait, err)
	}
	if _, err := p.engine.pauseForPermission(ctx, p.state, need, "p-three"); err != nil || !p.state.onHold() {
		t.Fatalf("another part's need lets the rest go on: %v", err)
	}
}

// A setting turned on in the project's settings lets the part that waits for
// it go on beside a worker that is still at it.
func TestASettingTurnedOnByHandReachesARunningBuild(t *testing.T) {
	t.Parallel()
	long, again := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(long) })
	defer finish()
	var asked atomic.Bool
	p := pausableParts(t, 2, func(id string) error {
		switch {
		case id == "p-long":
			<-long
		case asked.Swap(true):
			close(again)
		default:
			return &accessNeed{access: "home_folder", role: "worker"}
		}
		return nil
	}, "p-long", "p-home")
	ctx := runEngine(t, p.engine)
	waitFor(t, "the card", func() bool {
		wait := loadState(t, p.engine, p.state.ChannelID).Wait
		return wait.asks() && wait.CardID != ""
	})
	on := true
	if _, err := p.db.UpdateProjectSettings(ctx, p.state.ProjectID, nil, nil, &on, nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-again:
	case <-ctx.Done():
		t.Fatal("the part waited for the long one")
	}
	finish()
	waitFor(t, "the delivery", func() bool { return loadState(t, p.engine, p.state.ChannelID).Done })
}
