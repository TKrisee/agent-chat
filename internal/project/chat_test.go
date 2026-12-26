package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// runningWorker plans state and shows the worker of its first part as
// running. It returns the part's ID and the worker's name.
func runningWorker(t *testing.T, e *Engine, state *projectState, provider, model string) (string, string) {
	t.Helper()
	if err := e.projectPlan(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	partID := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, state.Plan.Parts[0].ID)
	worker, err := e.cfg.Store.SetPartWorker(t.Context(), state.ProjectID, partID, true, provider, model, "")
	if err != nil {
		t.Fatal(err)
	}
	return partID, worker.Name
}

// answerChat runs one Lead turn on the messages that wait and applies what
// it decided to s, as the run loop does.
func answerChat(t *testing.T, e *Engine, s *projectState) error {
	t.Helper()
	if err := e.save(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	at := e.takeLead(s)
	if at == nil {
		t.Fatal("the Lead is busy")
	}
	return errors.Join(e.talk(t.Context(), at), e.applyHanded(t.Context(), s))
}

// chatFixture is a project with two parts, p-main and p-tests, whose fake
// agents do what the test tells them. The test runs the app's own loop.
type chatFixture struct {
	*Engine
	t       *testing.T
	state   *projectState
	mu      sync.Mutex
	lead    []string               // Lead prompts, in order
	workers map[string]string      // a worker's first prompt, by part
	folders map[string]string      // where a part's worker works, and "conflict" for who resolves one
	writes  string                 // what every worker writes to notes.txt, after its part's ID; someone resolves the conflicts then
	stopped map[string]bool        // workers whose turn was cancelled
	finish  map[string]chan string // ends a part's worker turn with a message; one with a question mark says that it waits for the answer
	answer  func(prompt string) leadTurn
}

func newChatFixture(t *testing.T, parts ...string) *chatFixture {
	t.Helper()
	e, state, _ := checkedDelivery(t)
	f := &chatFixture{Engine: e, t: t, state: state, workers: map[string]string{}, folders: map[string]string{}, stopped: map[string]bool{}, finish: map[string]chan string{}}
	state.Delivery, state.Allowance = nil, 20
	state.Completed, state.Attempts = map[string]partReceipt{}, map[string]workspace.Worktree{}
	for i := range state.Plan.Parts {
		state.Plan.Parts[i].Check.Command = "true"
	}
	for _, id := range append(parts, "p-main", "p-tests") {
		f.finish[id] = make(chan string, 1)
	}
	f.answer = func(string) leadTurn { return leadTurn{Replies: []reply{{Text: "It goes well."}}} }
	e.slots = make(chan struct{}, 4)
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			if opts.Role == "lead" {
				f.mu.Lock()
				f.lead = append(f.lead, turn.Input)
				answer := f.answer
				f.mu.Unlock()
				if strings.Contains(turn.Input, "Answer once, ") {
					return jsonTurn(map[string]string{"answer": "It is made from your own pictures."})
				}
				return jsonTurn(answer(turn.Input))
			}
			if f.writes != "" && strings.Contains(turn.Input, "Resolve the merge conflicts in ") {
				f.mu.Lock()
				f.folders["conflict"] = opts.CWD
				f.mu.Unlock()
				if err := os.WriteFile(filepath.Join(opts.CWD, "notes.txt"), []byte("both\n"), 0o600); err != nil {
					return nil, err
				}
				return jsonTurn(workerReport{Status: "done", Summary: "Both are in."})
			}
			for id, finish := range f.finish {
				if strings.Contains(turn.Input, "Your part is "+id+" ") {
					f.mu.Lock()
					f.workers[id], f.folders[id] = turn.Input, opts.CWD
					f.mu.Unlock()
					if f.writes != "" {
						if err := os.WriteFile(filepath.Join(opts.CWD, "notes.txt"), []byte(id+f.writes), 0o600); err != nil {
							return nil, err
						}
					}
					select {
					case message := <-finish:
						if strings.HasSuffix(message, "?") {
							return jsonTurn(workerReport{Status: "blocked", Summary: "It waits.", Message: &message, Blocker: &blocker{Detail: message}})
						}
						if err := callRunCheck(ctx); err != nil {
							return nil, err
						}
						return jsonTurn(workerReport{Status: "done", Summary: "Done.", Message: &message})
					case <-ctx.Done():
						f.mu.Lock()
						f.stopped[id] = true
						f.mu.Unlock()
						return nil, ctx.Err()
					}
				}
			}
			return nil, errors.New("unexpected worker turn")
		}), nil
	})}}
	if err := e.projectPlan(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if err := e.save(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *chatFixture) worker(part string) string {
	return workerID(store.ProjectPartID(f.state.ProjectID, 1, part))
}

// send is the customer writing, to the Lead or to a tagged agent.
func (f *chatFixture) send(text, to string) store.Message {
	f.t.Helper()
	message, err := f.cfg.Store.Send(f.t.Context(), store.SendInput{ClientID: text, ChannelID: f.state.ChannelID, Text: text, TargetMemberID: to})
	if err == nil {
		err = f.Submit(f.t.Context(), message)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return message
}

// read is the project chat as "who → whom: text" lines.
func (f *chatFixture) read() string {
	log, err := f.chatLog(f.t.Context(), f.state.ProjectID, "", "", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return log
}

func (f *chatFixture) waitFor(what string, done func() bool) {
	f.t.Helper()
	waitFor(f.t, what, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return done()
	})
}

func (f *chatFixture) waiting() []store.Message {
	f.t.Helper()
	pending, err := f.cfg.Store.PendingProjectInputs(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return pending
}

func TestLeadAnswersWhileTheWorkersRun(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	hold := make(chan struct{})
	f.answer = func(string) leadTurn {
		<-hold
		return leadTurn{Replies: []reply{{Text: "Both parts are being built."}}}
	}
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	f.send("How far are you?", "")
	f.waitFor("the Lead's turn", func() bool { return len(f.lead) == 1 })
	// These two come while the Lead answers, and get one answer together.
	f.send("Will it be ready today?", "")
	f.send("And can I try it?", "")
	close(hold)
	f.waitFor("the second answer", func() bool { return strings.Count(f.read(), "Lead: Both parts are being built.") == 2 })
	waitFor(t, "the messages to be handled", func() bool { return len(f.waiting()) == 0 })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stopped) != 0 || len(f.lead) != 2 || !strings.Contains(f.lead[1], "Customer: Will it be ready today?\n") || !strings.Contains(f.lead[1], "Customer: And can I try it?\n\nAnswer now.") {
		t.Fatalf("stopped=%v, Lead turns:\n%s", f.stopped, strings.Join(f.lead, "\n---\n"))
	}
	if s := loadState(t, f.Engine, f.state.ChannelID); s.Plan.Revision != 1 || len(s.Completed) != 0 {
		t.Fatalf("answering changed the work: %+v", s.Plan)
	}
}

func TestANewPlanStopsOnlyWhatNoLongerFits(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t, "p-version")
	next := f.state.Plan
	prior := next.Revision
	next.Revision, next.BasedOn = prior+1, &prior
	next.Parts = slices.Clone(next.Parts[:1]) // the app adds the one it keeps
	next.Parts[0].ID, next.Parts[0].Goal = "p-version", "Print the usage and a version line"
	next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}}
	other := "Worker 2"
	f.answer = func(prompt string) leadTurn {
		if strings.HasPrefix(prompt, "New for you in the project chat:") {
			return leadTurn{Plan: &next, Replies: []reply{{Text: "I start the command again, with its version."}, {To: []string{other}, Text: "The command prints its version too."}}}
		}
		return leadTurn{Done: true, Review: &review{Milestone: 1, Revision: 2, Verdict: "accept", Summary: "Ready."}}
	}
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	f.send("It must also print its version.", "")
	// The other worker runs on: its turn ends only when the test says so.
	f.waitFor("the new part's worker", func() bool { return f.workers["p-version"] != "" })
	f.mu.Lock()
	if !f.stopped["p-main"] || f.stopped["p-tests"] {
		t.Errorf("stopped %v", f.stopped)
	}
	f.mu.Unlock()
	if chat := f.read(); !strings.Contains(chat, "Lead: I start the command again") || !strings.Contains(chat, "Lead → Worker 2: The command prints its version too.") {
		t.Fatalf("the answer waited for the workers:\n%s", chat)
	}
	f.finish["p-tests"] <- "Wrong input is refused now."
	f.finish["p-version"] <- "The command prints its version."
	waitFor(t, "the milestone", func() bool {
		return loadState(t, f.Engine, f.state.ChannelID).Plan.Revision == 2 && f.workersDone("p-tests", "p-version")
	})
	if chat := f.read(); !strings.Contains(chat, "Worker 2: Wrong input is refused now.") || !strings.Contains(chat, "Worker 1: The command prints its version.") {
		t.Fatalf("the reports aren't in the chat:\n%s", chat)
	}
}

// A long milestone goes through many folders, and each can be large: one that
// nothing uses any more goes while the other parts still build.
func TestAFolderNothingUsesGoesDuringTheWork(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t, "p-first", "p-second", "p-after")
	f.writes = " was here\n"
	parts := f.state.Plan.Parts
	base := parts[0]
	base.Dependencies = nil
	part := func(id string, on ...string) partSpec {
		p := base
		p.ID, p.Dependencies = id, on
		return p
	}
	f.state.Plan.Parts = []partSpec{part("p-first"), part("p-second"), part("p-main"), part("p-tests")}
	f.state.Plan.Revision++
	if err := f.projectPlan(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	if err := f.save(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	next := f.state.Plan
	prior := next.Revision
	next.Revision, next.BasedOn = prior+1, &prior
	next.Parts = []partSpec{part("p-after", "p-first")}
	next.Changes = planChanges{Keep: []string{"p-first", "p-second", "p-tests"}, Cancel: []string{"p-main"}}
	f.answer = func(prompt string) leadTurn {
		if strings.Contains(prompt, "Leave the main part out.") {
			return leadTurn{Plan: &next, Replies: []reply{{Text: "I change the plan."}}}
		}
		return leadTurn{}
	}
	runEngine(t, f.Engine)
	f.waitFor("the workers", func() bool { return len(f.workers) == 4 })
	there := func(who string) bool {
		_, err := os.Stat(f.folders[who])
		return err == nil
	}
	f.finish["p-first"] <- "The first is in."
	waitFor(t, "the first part", func() bool { return f.workersDone("p-first") })
	f.finish["p-second"] <- "The second is in."
	waitFor(t, "the second part", func() bool { return f.workersDone("p-second") })
	f.waitFor("the conflict's folder to go", func() bool { return f.folders["conflict"] != "" && !there("conflict") })
	f.mu.Lock()
	if !there("p-first") || !there("p-second") {
		t.Error("the folder of a part whose check may run again before the delivery is gone")
	}
	f.mu.Unlock()
	f.send("Leave the main part out.", "")
	f.waitFor("the folders the new plan has no use for", func() bool { return !there("p-main") && !there("p-first") })
	f.mu.Lock()
	defer f.mu.Unlock()
	if !there("p-second") || !there("p-tests") || f.stopped["p-tests"] {
		t.Error("the new plan took a folder it still uses")
	}
	saved := gittest.Git(t, f.state.Repository.Folder, "for-each-ref", "--format=%(refname)", "refs/agentchat/archives/"+f.state.ProjectID)
	if saved == "" || strings.Contains(saved, "\n") || gittest.Git(t, f.state.Repository.Folder, "show", saved+":notes.txt") != "p-main was here" {
		t.Errorf("the stopped worker's unsaved work is kept as %q", saved)
	}
}

// A Pause that comes while the last part is combined holds before the
// milestone's own check, which can take long.
func TestAPauseAtTheEndOfTheBuildHolds(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.writes = " was here\n"
	f.cfg.Workspaces.Dropped = func(folder string) error {
		f.mu.Lock()
		last := folder == f.folders["conflict"]
		f.mu.Unlock()
		if !last {
			return nil
		}
		message, err := f.cfg.Store.QueueControl(t.Context(), f.state.ProjectID, "late", "pause")
		if err == nil {
			err = f.Submit(t.Context(), message)
		}
		time.Sleep(300 * time.Millisecond)
		return err
	}
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	f.finish["p-main"] <- "The command is in."
	f.finish["p-tests"] <- "The tests are in."
	waitFor(t, "the pause", func() bool { return loadState(t, f.Engine, f.state.ChannelID).Control == "pause" })
	if s := loadState(t, f.Engine, f.state.ChannelID); len(s.Completed) != 2 || s.Delivery != nil {
		t.Fatalf("%d parts are done, and the delivery began after the Pause: %+v", len(s.Completed), s.Delivery)
	}
}

// A folder that is still being deleted holds space that the next part needs.
func TestAPartWaitsForTheSpaceBeingFreed(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.writes = " was here\n"
	f.state.Plan.Parts[1].Dependencies = []string{"p-main"}
	var deleting atomic.Bool
	f.cfg.AdmitWork = func(string) error {
		if deleting.Load() {
			return &platform.LowDiskError{Free: 1, Floor: 2}
		}
		return nil
	}
	f.cfg.Workspaces.Dropped = func(string) error {
		deleting.Store(true)
		time.Sleep(time.Second)
		deleting.Store(false)
		return nil
	}
	f.state.Plan.Revision++
	if err := errors.Join(f.projectPlan(t.Context(), f.state), f.save(t.Context(), f.state)); err != nil {
		t.Fatal(err)
	}
	runEngine(t, f.Engine)
	f.waitFor("the first worker", func() bool { return len(f.workers) == 1 })
	f.finish["p-main"] <- "The command is in."
	f.waitFor("the second worker", func() bool { return len(f.workers) == 2 })
	if s := loadState(t, f.Engine, f.state.ChannelID); s.Wait != nil {
		t.Errorf("the project waits for space that is being freed: %+v", s.Wait)
	}
}

func TestAPartDoneAgainGoesOnInItsFolder(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	next := f.state.Plan
	prior := next.Revision
	next.Revision, next.BasedOn = prior+1, &prior
	next.Parts = slices.Clone(next.Parts)
	next.Parts[0].Goal = "Print the usage and a version line"
	next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}}
	f.answer = func(string) leadTurn { return leadTurn{Plan: &next} }
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	folder := loadState(t, f.Engine, f.state.ChannelID).Attempts["p-main"].Path
	f.send("It must also print its version.", "")
	f.waitFor("the part's next worker", func() bool { return strings.Contains(f.workers["p-main"], "version line") })
	f.mu.Lock()
	defer f.mu.Unlock()
	if input := f.workers["p-main"]; !strings.Contains(input, folder) || !strings.Contains(input, "This part was worked on before") {
		t.Fatalf("the next worker doesn't go on in %s:\n%s", folder, input)
	}
}

// The customer can change what the project should become while it is built:
// what is being built goes on, and the milestones after it change.
func TestTheCustomerChangesTheGoalDuringTheWork(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	online := milestone{Number: 2, Title: "Online for your customers", Requirements: []string{"r-online"}, TryIt: "Open it on your phone"}
	f.state.Requirements = append(f.state.Requirements, requirement{ID: "r-online", Text: "It is on the internet."})
	f.state.Roadmap = append(f.state.Roadmap, online, milestone{Number: 3, Title: "Payments", TryIt: "Pay"})
	if err := f.save(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	next := f.state.Plan
	prior := next.Revision
	next.Revision, next.BasedOn = prior+1, &prior
	next.Parts, next.Changes = nil, planChanges{Keep: []string{"p-main", "p-tests"}}
	next.Milestone.Name = "The command"
	reminders := milestone{Number: 2, Name: "Mails", Title: "Reminders", Requirements: []string{"r-reminders"}, TryIt: "Wait a day"}
	f.answer = func(string) leadTurn {
		return leadTurn{Plan: &next, Roadmap: &roadmapChange{
			Requirements: []requirement{{ID: "r-reminders", Text: "Customers get a reminder."}},
			Milestones:   []milestone{f.state.Roadmap[0], reminders},
		}}
	}
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	f.send("Don't put it online, remind people the day before instead.", "")
	waitFor(t, "the new roadmap", func() bool { return loadState(t, f.Engine, f.state.ChannelID).Plan.Revision == next.Revision })
	s := loadState(t, f.Engine, f.state.ChannelID)
	if len(s.Roadmap) != 2 || s.Roadmap[1].Title != "Reminders" || !slices.ContainsFunc(s.Requirements, func(r requirement) bool { return r.ID == "r-reminders" }) {
		t.Fatalf("the roadmap didn't change: %+v %+v", s.Roadmap, s.Requirements)
	}
	waitFor(t, "the roadmap on the screen", func() bool {
		snapshot, err := f.cfg.Store.Snapshot(t.Context())
		return err == nil && len(snapshot.Milestones) == 2 && snapshot.Milestones[1].Title == "Reminders" && snapshot.Milestones[1].Name == "Mails" && snapshot.Milestones[0].Name == "The command"
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stopped) != 0 {
		t.Fatalf("the change stopped work it kept: %v", f.stopped)
	}
}

// After Stop, a message that says to go on starts the work again. Others
// leave it stopped, also one with a new plan.
func TestAMessageStartsStoppedWorkAgain(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	next := f.state.Plan
	prior := next.Revision
	next.Revision, next.BasedOn = prior+1, &prior
	next.Changes = planChanges{Keep: []string{"p-main", "p-tests"}}
	f.answer = func(prompt string) leadTurn {
		if strings.Contains(prompt, "Worker 1: Go on") {
			return leadTurn{GoOn: strings.Contains(prompt, "Return go_on true"), Replies: []reply{{Text: "I go on."}}}
		}
		return leadTurn{Plan: &next, Replies: []reply{{Text: "It is stopped."}}}
	}
	early := f.send("Make it blue", "") // the Lead reads it only after the Stop
	f.state.Control, f.state.ControlSeq = "stop", early.Seq+1
	if err := f.save(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	runEngine(t, f.Engine)
	waitFor(t, "the new plan", func() bool { return len(f.waiting()) == 0 })
	if s := loadState(t, f.Engine, f.state.ChannelID); s.Control != "stop" || s.Plan.Revision != next.Revision {
		t.Fatalf("control %q, revision %d", s.Control, s.Plan.Revision)
	}
	f.send("Go on", f.worker("p-main")) // nobody else answers for a worker now
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
}

// A message from before the Stop can't undo it, also when the Lead was still
// reading it.
func TestAnOlderMessageCannotUndoAStop(t *testing.T) {
	t.Parallel()
	s := &projectState{Control: "stop", ControlSeq: 7}
	if s.goOn(store.Message{Seq: 6}); s.Control != "stop" {
		t.Fatal("the older message started the work")
	}
	if s.goOn(store.Message{Seq: 8}); s.Control != "" {
		t.Fatal("the newer message didn't start the work")
	}
}

// Work that a problem paused goes on when the customer says so, with its
// turns and repairs back as after Resume.
func TestAMessageStartsPausedWorkAgain(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.answer = func(prompt string) leadTurn {
		return leadTurn{GoOn: strings.Contains(prompt, "The work is paused: the page stays empty"), Replies: []reply{{Text: "I try it again."}}}
	}
	f.state.Turns, f.state.Allowance, f.state.Repairs = 12, 12, 2
	f.state.pause(time.Time{}, "the page stays empty")
	if err := f.save(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	runEngine(t, f.Engine)
	f.send("Please try again.", "")
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
}

// While a Pause waits for the running turns, the Lead still answers, Resume
// undoes it, and Stop still stops.
func TestTheChatGoesOnWhileAPauseWaits(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	runEngine(t, f.Engine)
	press := func(id, action string) {
		message, err := f.cfg.Store.QueueControl(t.Context(), f.state.ProjectID, id, action)
		if err == nil {
			err = f.Submit(t.Context(), message)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	control := func(want string) {
		waitFor(t, "the button "+want, func() bool { return loadState(t, f.Engine, f.state.ChannelID).Control == want })
	}
	press("1", "pause")
	control("pause")
	press("2", "resume")
	control("")
	press("3", "pause")
	control("pause")
	f.send("How far are you?", "")
	f.waitFor("the answer", func() bool { return strings.Contains(f.read(), "Lead: It goes well.") && len(f.stopped) == 0 })
	press("4", "stop")
	f.waitFor("the stop", func() bool { return len(f.stopped) == 2 })
	control("stop")
}

// A worker that waited for an answer finds it in the project's context.
func TestAWaitingWorkerGetsTheAnswer(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	if err := f.saveQuestions(t.Context(), f.state, []question{{Text: "Which colour?", Blocking: true, Parts: []string{"p-main"}}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.answer = func(string) leadTurn {
		return leadTurn{Answered: []string{openCard(t, f.Engine, f.state.ChannelID).ID}, Assumptions: []string{"The buttons are teal."}}
	}
	runEngine(t, f.Engine)
	f.waitFor("the other worker", func() bool { return len(f.workers) == 1 && f.workers["p-tests"] != "" })
	f.send("Teal, like my logo.", "")
	f.waitFor("the worker that waited", func() bool { return len(f.workers) == 2 })
	context, err := os.ReadFile(filepath.Join(f.cfg.ContextDir, "project-"+safeID(f.state.ProjectID), "context.json"))
	if err != nil || !strings.Contains(string(context), "Teal, like my logo.") || !strings.Contains(string(context), "The buttons are teal.") {
		t.Fatalf("the answer isn't there: %v\n%s", err, context)
	}
}

// The Lead takes back a rule that a newer one replaces, by the ID the project's
// context shows, and no agent reads the old one any more.
func TestANewRuleReplacesTheOldOne(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.state.Assumptions = []string{"The page is wide.", "The buttons are blue.", "The text is large."}
	handled(t, f.save(t.Context(), f.state))
	context := func() string {
		file, err := f.contextPacket(t.Context(), loadState(t, f.Engine, f.state.ChannelID))
		handled(t, err)
		data, err := os.ReadFile(file)
		handled(t, err)
		return string(data)
	}
	id := noteID("The buttons are blue.")
	if seen := context(); !strings.Contains(seen, id) {
		t.Fatalf("the context has no ID for it: %s", seen)
	}
	f.answer = func(prompt string) leadTurn {
		if !strings.Contains(prompt, "have no blue, wide") { // all that are wrong at once: there is one more try
			return leadTurn{Assumptions: []string{"The buttons are teal."}, Dropped: []string{"blue", id, "wide"}}
		}
		return leadTurn{Assumptions: []string{"The buttons are teal.", "The page is wide."}, Dropped: []string{id}}
	}
	runEngine(t, f.Engine)
	f.send("Teal buttons, not blue.", "")
	waitFor(t, "the new rule", func() bool {
		return slices.Equal(loadState(t, f.Engine, f.state.ChannelID).Assumptions, []string{"The text is large.", "The buttons are teal.", "The page is wide."})
	})
	f.mu.Lock()
	f.answer = func(string) leadTurn { return leadTurn{Dropped: []string{noteID("The page is wide.")}} }
	f.mu.Unlock()
	f.send("The page can be any width.", "")
	waitFor(t, "a rule to go without a new one", func() bool { return len(loadState(t, f.Engine, f.state.ChannelID).Assumptions) == 2 })
	if seen := context(); strings.Contains(seen, "blue") || strings.Contains(seen, "wide") {
		t.Fatalf("the agents still read the old rule: %s", seen)
	}
}

// A worker that can't go on holds up nobody else: the Lead hears it at once and
// has to say how the part goes on, and its answer or the customer's starts the
// part again while the others still run.
func TestAStoppedPartGoesOnWhileTheOthersRun(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	name := ""
	f.answer = func(prompt string) leadTurn {
		switch {
		case strings.Contains(prompt, "Validation errors"):
			return leadTurn{Replies: []reply{{To: []string{name}, Text: "Take teal."}}}
		case strings.Contains(prompt, "Round, please."):
			return leadTurn{Answered: []string{openCard(t, f.Engine, f.state.ChannelID).ID}}
		case strings.Contains(prompt, "Round or square?"):
			return leadTurn{Questions: []question{{Text: "Which shape do you like?", Blocking: true, Parts: []string{"p-main"}}}}
		}
		return leadTurn{} // leaves the part without a word
	}
	runEngine(t, f.Engine)
	again := func(what, brief string) {
		t.Helper()
		f.waitFor(what, func() bool { return strings.Contains(f.workers["p-main"], brief) })
	}
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	worker, err := f.cfg.Store.Member(t.Context(), f.state.ProjectID, f.worker("p-main"))
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	name = worker.Name
	f.mu.Unlock()
	f.finish["p-main"] <- "Which colour?"
	again("the Lead's answer to the worker", "Take teal.")
	f.finish["p-main"] <- "Round or square?"
	f.waitFor("the question to the customer", func() bool { return strings.Contains(f.read(), "Which shape do you like?") })
	f.send("Round, please.", "")
	again("the worker with the customer's answer", "Round or square?")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stopped) != 0 || len(f.lead) != 4 {
		t.Fatalf("stopped %v after %d turns of the Lead", f.stopped, len(f.lead))
	}
}

// Neither does a finished part that can't be combined with the others.
func TestAPartThatCannotBeCombinedHoldsUpOnlyItself(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t, "p-more")
	more := f.state.Plan.Parts[0]
	more.ID, more.Title = "p-more", "More"
	f.state.Plan.Parts, f.state.Plan.Revision = append(f.state.Plan.Parts, more), f.state.Plan.Revision+1
	if err := errors.Join(f.projectPlan(t.Context(), f.state), f.save(t.Context(), f.state)); err != nil {
		t.Fatal(err)
	}
	name := ""
	f.answer = func(string) leadTurn {
		return leadTurn{Replies: []reply{{To: []string{name}, Text: "Try it once more."}}}
	}
	runEngine(t, f.Engine)
	f.waitFor("all workers", func() bool { return len(f.workers) == 3 })
	worker, err := f.cfg.Store.Member(t.Context(), f.state.ProjectID, f.worker("p-more"))
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	name = worker.Name
	f.mu.Unlock()
	for id, tree := range loadState(t, f.Engine, f.state.ChannelID).Attempts {
		gittest.Write(t, tree.Path, "same.txt", id+"\n")
	}
	f.finish["p-main"] <- "Done."
	waitFor(t, "the first part", func() bool { _, done := loadState(t, f.Engine, f.state.ChannelID).Completed["p-main"]; return done })
	f.finish["p-more"] <- "Done." // the fixture has no agent for the conflict
	f.waitFor("the worker with the Lead's answer", func() bool { return strings.Contains(f.workers["p-more"], "Try it once more.") })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stopped) != 0 || len(f.lead) != 1 || !strings.Contains(f.lead[0], "couldn't be combined") {
		t.Fatalf("stopped %v, the Lead heard: %v", f.stopped, f.lead)
	}
}

// What fails before the Lead has looked is one failure. The Lead owes a word on
// every part that waits, except when its plan has dropped it or an open question
// holds the whole project. The third failure in a row pauses the project.
func TestWhatTheLeadOwesPartsThatStopped(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	ctx, parts := t.Context(), f.state.Plan.Parts
	fail := func(part partSpec) {
		t.Helper()
		if err := f.partStopped(ctx, f.state, partResult{part: part, err: errors.New("the check failed")}); err != nil {
			t.Fatal(err)
		}
	}
	fail(parts[0])
	fail(parts[1])
	notes := f.waiting()
	owed := f.settled(ctx, f.state, leadTurn{}, notes)
	if f.state.Failures != 1 || owed == nil || !strings.Contains(owed.Error(), parts[0].ID) || !strings.Contains(owed.Error(), parts[1].ID) {
		t.Fatalf("%d failures, and the Lead owes: %v", f.state.Failures, owed)
	}
	f.state.Plan.Parts = parts[1:]
	if held := f.state.stopped(notes); !slices.Equal(held, []string{parts[1].ID}) {
		t.Fatalf("held after the plan dropped one: %v", held)
	}
	f.state.Failures = 2
	if err := f.cfg.Store.MarkProjectInput(ctx, messageIDs(notes)...); err != nil {
		t.Fatal(err)
	}
	fail(parts[0])
	if fail(parts[1]); !f.state.paused() || len(f.waiting()) != 0 {
		t.Fatal("the third failure doesn't pause the project")
	}
	f.state.resume()
	if err := f.saveQuestions(ctx, f.state, []question{{Text: "Which colour?", Blocking: true}}, "test"); err != nil {
		t.Fatal(err)
	}
	if err := f.settled(ctx, f.state, leadTurn{}, notes); err != nil {
		t.Fatalf("the open question isn't enough: %v", err)
	}
}

// When the Lead can't be reached, a part that waits for it pauses the project,
// and the customer hears that their message has to come again.
func TestAnUnreachableLeadPausesAPartThatWaits(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	ctx := t.Context()
	f.send("How far are you?", "")
	if err := f.partStopped(ctx, f.state, partResult{part: f.state.Plan.Parts[0], err: errBlocked}); err != nil {
		t.Fatal(err)
	}
	if err := f.unreadable(ctx, f.state, &seat{channelID: f.state.ChannelID, heard: f.waiting()}, errors.New("no answer")); err != nil {
		t.Fatal(err)
	}
	err := f.applyHanded(ctx, f.state)
	messages, readErr := f.cfg.Store.FilterMessages(ctx, f.state.ChannelID, "", false, 0, 50)
	told := slices.ContainsFunc(messages, func(m store.Message) bool { return strings.Contains(m.Text, "Please send your message again.") })
	if err = errors.Join(err, readErr); err != nil || !f.state.paused() || len(f.waiting()) != 0 || !told {
		t.Fatalf("paused %v, %d wait, told %v: %v", f.state.paused(), len(f.waiting()), told, err)
	}
}

// A Deny stops only the part that asked. When the Lead leaves the need in the
// plan, the same Deny counts again, so that ends in a pause, not in a loop.
func TestADenyHoldsOnlyThePartThatAsked(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	ctx, part := t.Context(), f.state.Plan.Parts[0].ID
	ask := func() {
		t.Helper()
		if err := f.cfg.Store.MarkProjectInput(ctx, messageIDs(f.waiting())...); err != nil {
			t.Fatal(err)
		}
		if asked, err := f.pauseForPermission(ctx, f.state, &accessNeed{access: "home_folder", role: "worker"}, part); err != nil || !asked {
			t.Fatalf("no card: %v", err)
		}
	}
	ask()
	// Another part that needs something else waits too, and asks for it afterwards.
	other := f.state.Plan.Parts[1].ID
	if asked, err := f.pauseForPermission(ctx, f.state, &accessNeed{access: "outside_sandbox", role: "worker"}, other); err != nil || !asked {
		t.Fatalf("the other part doesn't wait: %v", err)
	}
	if held, _ := f.heldParts(ctx, f.state); !slices.Equal(held, []string{part, other}) {
		t.Fatalf("held %v while the card is open", held)
	}
	answer, err := f.cfg.Store.QueueAnswer(ctx, f.state.Wait.CardID, "deny", "", "decline_permission")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.answerCard(ctx, f.state, answer); err != nil {
		t.Fatal(err)
	}
	for failures := 1; failures <= 2; failures++ {
		if held := f.state.stopped(f.waiting()); !slices.Equal(held, []string{part}) || f.parked(ctx, f.state) || f.state.Failures != failures {
			t.Fatalf("held %v, parked %v, %d failures", held, f.parked(ctx, f.state), f.state.Failures)
		}
		ask()
	}
	if !f.state.paused() {
		t.Fatal("the same Deny goes round for ever")
	}
}

// The Lead's talk and the work write down the project for their agents at once.
func TestTheContextIsWrittenFromSeveralSidesAtOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "context.json")
	var writers sync.WaitGroup
	for range 50 {
		writers.Go(func() {
			if err := writeStateFile(path, []byte("{}")); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
}

// After a restart a milestone's parts go on at once, also while the Lead still
// has to answer what the customer wrote.
func TestTheWorkGoesOnAfterARestartBesideAnUnansweredMessage(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.state.BranchMode = &onlineMode{Number: 1}
	if err := f.save(t.Context(), f.state); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	f.answer = func(string) leadTurn {
		<-hold
		return leadTurn{Replies: []reply{{Text: "It goes well."}}}
	}
	f.send("How far are you?", "")
	runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	if len(f.waiting()) != 1 {
		t.Fatal("the work waited for the answer")
	}
	close(hold)
	f.waitFor("the answer", func() bool { return len(f.waiting()) == 0 })
}

// A card that asks to connect a tool closes with the app's news that it can be
// used, without a word from the operator, and nothing waits for it any more.
func TestTheNewsOfAConnectionSettlesTheCardThatAskedForIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newChatFixture(t)
	server := "levels"
	steps := []store.SetupStep{{Text: "Add the levels server in Settings.", Server: &server}, {Text: "Switch it on for this project.", Server: &server}}
	if err := f.saveQuestions(ctx, f.state, []question{{Text: "Can you connect the level editor?", Setup: steps, Blocking: true, Parts: []string{"p-main"}}}, "test"); err != nil {
		t.Fatal(err)
	}
	card := openCard(t, f.Engine, f.state.ChannelID)
	if len(card.Card.Setup) != 2 || card.Card.Setup[1].Text != steps[1].Text {
		t.Fatalf("the card says to do %+v", card.Card.Setup)
	}
	f.answer = func(input string) leadTurn {
		if !strings.Contains(input, steps[0].Text+"\n- "+steps[1].Text+"\n") {
			t.Errorf("the Lead doesn't see what the card says to do:\n%s", input)
		}
		return leadTurn{Answered: []string{card.ID}}
	}
	servers, err := f.cfg.Store.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"levels": {Command: "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.Store.UpdateProjectSettings(ctx, f.state.ProjectID, nil, map[string]store.MCPRoles{servers[0].ID: {Worker: true}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := answerChat(t, f.Engine, f.state); err != nil {
		t.Fatal(err)
	}
	if held, all := f.heldParts(ctx, f.state); all || len(held) != 0 {
		t.Fatalf("still waiting: %v %v", held, all)
	}
	if card, err = f.cfg.Store.Message(ctx, card.ID); err != nil || card.Card.Answered != "The workers can use levels now." {
		t.Fatalf("the card shows %q, %v", card.Card.Answered, err)
	}
}

// Once the last question is settled, a finished project shows that again.
func TestASettledQuestionLeavesNoWaitBehind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newChatFixture(t)
	f.state.Done = true
	if err := f.saveQuestions(ctx, f.state, []question{{Text: "Which colour next?", Blocking: true}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.answer = func(string) leadTurn {
		return leadTurn{Answered: []string{openCard(t, f.Engine, f.state.ChannelID).ID}}
	}
	f.send("Never mind.", "")
	if err := answerChat(t, f.Engine, f.state); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.cfg.Store.Snapshot(ctx)
	if err != nil || snapshot.Projects[0].Status != "done" {
		t.Fatalf("the project shows %+v, %v", snapshot.Projects, err)
	}
}

func (f *chatFixture) workersDone(parts ...string) bool {
	s := loadState(f.t, f.Engine, f.state.ChannelID)
	return !slices.ContainsFunc(parts, func(id string) bool { _, done := s.Completed[id]; return !done })
}

func TestATagGoesToThatAgentAlone(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.slots = make(chan struct{}, 1) // the second worker waits for the first
	runEngine(t, f.Engine)
	f.waitFor("the first worker", func() bool { return len(f.workers) == 1 })
	f.mu.Lock()
	first, second := "p-main", "p-tests"
	if f.workers[first] == "" {
		first, second = second, first
	}
	f.mu.Unlock()
	// A real turn takes the message at its next step.
	turn := &recordedSteer{}
	leave := f.listen(&seat{member: f.worker(first), channelID: f.state.ChannelID}, turn)
	f.send("Make it blue.", f.worker(first))
	early := f.send("Add my logo.", f.worker(second))
	waitFor(t, "the running worker to get its message", func() bool {
		return !slices.ContainsFunc(f.waiting(), func(m store.Message) bool { return m.ID != early.ID })
	})
	if len(turn.inputs) != 1 || !strings.Contains(turn.inputs[0], "Make it blue.") || len(f.waiting()) != 1 {
		t.Fatalf("running worker heard %q, waiting: %+v", turn.inputs, f.waiting())
	}
	leave()
	f.finish[first] <- "The command works."
	f.waitFor("the second worker", func() bool { return f.workers[second] != "" })
	f.mu.Lock()
	if prompt := f.workers[second]; !strings.Contains(prompt, "Add my logo.") || strings.Contains(prompt, "Make it blue.") || len(f.lead) != 0 {
		t.Errorf("the second worker's assignment misses its message, or the Lead was woken %d times:\n%s", len(f.lead), prompt)
	}
	f.mu.Unlock()
	waitFor(t, "its message to be handled", func() bool { return len(f.waiting()) == 0 })

	// The first worker has finished, so the Lead answers for it.
	f.send("Can it be darker?", f.worker(first))
	f.waitFor("the Lead's answer", func() bool { return strings.Contains(f.read(), "Lead: It goes well.") })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lead) != 1 || !strings.Contains(f.lead[0], "(finished): Can it be darker?") || !strings.Contains(f.lead[0], "Add my logo.") {
		t.Fatalf("the Lead didn't see what the customer told the workers:\n%s", strings.Join(f.lead, "\n---\n"))
	}
}

// The customer's emoji reaches the one who wrote the message, at its next step.
func TestTheCustomersReactionReachesItsAuthorAtWork(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	author, other, lead := &recordedSteer{}, &recordedSteer{}, &recordedSteer{}
	var leave []func()
	for name, turn := range map[string]*recordedSteer{"p-main": author, "p-tests": other} {
		leave = append(leave, f.listen(&seat{member: f.worker(name), channelID: f.state.ChannelID}, turn))
	}
	leave = append(leave, f.listen(f.takeLead(f.state), lead))
	shown, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-main"), Text: "Here is your logo."})
	if err != nil {
		t.Fatal(err)
	}
	f.Reacted(t.Context(), shown, "👍")
	// Their words about it went to the Lead. The author hears them with the next emoji, so it needn't ask.
	if _, err := f.cfg.Store.Send(t.Context(), store.SendInput{ChannelID: f.state.ChannelID, ClientID: "why", ReplyTo: shown.ID, Text: "The green is ugly."}); err != nil {
		t.Fatal(err)
	}
	f.Reacted(t.Context(), shown, "👎")
	// Its report is only in the task's own thread.
	if err := f.cfg.Store.SendPartMessage(t.Context(), store.PartMessageInput{ProjectID: f.state.ProjectID, PartID: store.ProjectPartID(f.state.ProjectID, 1, "p-main"), ClientID: "report", Text: "The logo is done.", Author: shown.Author}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.cfg.Store.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	thread := snapshot.Messages["thread:"+store.ProjectPartID(f.state.ProjectID, 1, "p-main")]
	f.Reacted(t.Context(), thread[len(thread)-1], "🎉")
	for _, done := range leave {
		done()
	}
	for _, turn := range []*recordedSteer{author, lead} {
		heard := strings.Join(turn.inputs, "\n")
		if len(turn.inputs) != 3 || !strings.Contains(heard, "👍") || !strings.Contains(heard, "The logo is done.") || strings.Count(heard, "Here is your logo.") != 2 || strings.Count(heard, "The green is ugly.") != 1 {
			t.Errorf("heard %q", turn.inputs)
		}
	}
	if len(other.inputs) != 0 {
		t.Errorf("the other worker was interrupted: %q", other.inputs)
	}
}

// deafSteer is a turn that thinks and hears nothing until it is woken.
type deafSteer struct {
	awake chan struct{}
	heard chan string
}

func (d *deafSteer) Steer(ctx context.Context, input string) error {
	select {
	case <-d.awake:
		d.heard <- input
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A Lead that thinks for long can't hear the customer. A short turn beside it
// answers them, and the busy turn gets the message later, with that answer.
func TestTheCustomerGetsAnAnswerWhileTheLeadThinks(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.patience = 20 * time.Millisecond
	at, turn := f.takeLead(f.state), &deafSteer{awake: make(chan struct{}), heard: make(chan string, 9)}
	defer f.listen(at, turn)()
	runEngine(t, f.Engine)
	asked := f.send("Where are these from?", "")
	answer := fmt.Sprintf("Lead (about #%d from Customer “Where are these from?”): It is made from your own pictures.", asked.Seq)
	waitFor(t, "the answer", func() bool { return strings.Contains(f.read(), answer) })
	if len(f.waiting()) != 1 {
		t.Fatal("the busy Lead no longer gets the message")
	}
	close(turn.awake)
	if heard := <-turn.heard; !strings.Contains(heard, "Customer: Where are these from?") || !strings.Contains(heard, "You have already answered this: “It is made from your own pictures.”") {
		t.Fatalf("heard %q", heard)
	}
	if chat := f.read(); strings.Count(chat, answer) != 1 || len(turn.heard) != 0 {
		t.Fatalf("answered more than once:\n%s", chat)
	}
}

// The work waits for a message that the busy Lead hasn't heard, also while a
// turn beside it answers: it may say not to deliver.
func TestNothingGoesOnOverAnUnheardMessage(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	wish := f.send("Don't deliver it yet.", "")
	f.given[wish.ID] = true
	if err := f.inputQueued(t.Context(), f.state); err != nil {
		t.Fatal("a message that an agent has holds up the work")
	}
	f.unheard[wish.ID] = true
	if f.inputQueued(t.Context(), f.state) == nil {
		t.Fatal("the work goes on over a message nobody heard")
	}
}

func TestAnAnswerNamesTheMessageItIsTo(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	var wish store.Message
	f.answer = func(string) leadTurn { return leadTurn{Replies: []reply{{Text: "Blue it is.", On: wish.Seq}}} }
	wish = f.send("Make it blue.", "")
	runEngine(t, f.Engine)
	waitFor(t, "the Lead's answer", func() bool {
		return strings.Contains(f.read(), fmt.Sprintf("Lead (about #%d from Customer “Make it blue.”): Blue it is.", wish.Seq))
	})
}

// The Lead and a worker react to messages of anyone, and read the reactions.
func TestAgentsReactToMessages(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	var wish store.Message
	f.answer = func(string) leadTurn { return leadTurn{Replies: []reply{{Text: "👍", On: wish.Seq}}} }
	wish = f.send("Make it blue.", "")
	runEngine(t, f.Engine)
	waitFor(t, "the Lead's reaction", func() bool { return strings.Contains(f.read(), "Make it blue. [👍 from Lead]") })
	args, _ := json.Marshal(map[string]any{"text": "😄", "on": wish.Seq})
	if _, err := f.chatTools(f.state.ProjectID, f.worker("p-main"))[0].Handle(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	log, err := f.chatLog(t.Context(), f.state.ProjectID, "", "", nil)
	if want := fmt.Sprintf("#%d %s Customer: Make it blue. [👍 from Lead] [😄 from Worker 1]", wish.Seq, wish.At.Local().Format(clock)); err != nil || !strings.HasPrefix(log, want) || strings.Contains(log, "Lead: ") {
		t.Fatalf("chat: %s %v", log, err)
	}
}

// Who starts after a pause learns that it is over, from a line that nobody can
// answer because it has no number.
func TestEveryAgentLearnsThatThePauseIsOver(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	for _, action := range []string{"pause", "resume"} {
		if _, err := f.cfg.Store.QueueControl(t.Context(), f.state.ProjectID, action, action); err != nil {
			t.Fatal(err)
		}
	}
	lead, err := f.leadChat(t.Context(), f.state, nil)
	handled(t, err)
	worker, err := f.workerChat(t.Context(), f.state.ProjectID, f.worker("p-main"))
	handled(t, err)
	for name, seen := range map[string]string{"Lead": lead, "worker": worker} {
		paused, resumed := strings.Index(seen, " The customer pressed Pause: "), strings.Index(seen, " The customer pressed Resume: ")
		if paused < 0 || resumed < paused || strings.Contains(seen, "/resume") || strings.Contains(seen, "#") {
			t.Fatalf("the %s sees: %s", name, seen)
		}
	}
	// "Go on" in the chat ends a pause too, and only the Lead reads that.
	if !strings.Contains(worker, "any stop or pause before this is over") {
		t.Fatalf("the worker sees: %s", worker)
	}
}

// Several agents may answer the customer's message, but not with the same: the
// second reads the answer that is there before it posts its own.
func TestASecondAnswerSaysOnlyWhatIsNew(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	post := func(member string, args map[string]any) error {
		data, _ := json.Marshal(args)
		_, err := f.chatTools(f.state.ProjectID, member)[0].Handle(t.Context(), data)
		return err
	}
	wish := f.send("The arms look broken.", "")
	tools := f.chatTools(f.state.ProjectID, f.worker("p-main"))
	again := func(text string) error {
		data, _ := json.Marshal(map[string]any{"text": text, "on": wish.Seq})
		_, err := tools[0].Handle(t.Context(), data)
		return err
	}
	handled(t, post(leadID(f.state.ProjectID), map[string]any{"text": "You're right, they get fixed.", "on": wish.Seq}))
	if err := again("You're right, I'm fixing them."); err == nil || !strings.Contains(err.Error(), "Lead has already answered this") || !strings.Contains(err.Error(), "they get fixed.") || strings.Contains(f.read(), "I'm fixing them") {
		t.Fatalf("the worker says it again: %v", err)
	}
	handled(t, again("👍"))
	handled(t, again("They are ready at 19:00."))
	handled(t, again("Here they are."))
	handled(t, post(leadID(f.state.ProjectID), map[string]any{"text": "The legs too.", "on": wish.Seq}))
	passed, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: leadID(f.state.ProjectID), To: "Worker 2", Text: "Fix the arms.", On: wish.Seq})
	handled(t, err)
	if err := post(f.worker("p-tests"), map[string]any{"text": "I'm fixing them.", "on": passed.Seq}); err == nil {
		t.Fatal("the worker says it again on the Lead's message")
	}
	handled(t, post(f.worker("p-tests"), map[string]any{"text": "Bent or straight?", "ask": []string{"Bent"}, "on": wish.Seq}))
}

// A worker asks the customer, and gets their press at its next step, once.
func TestAWorkerGetsTheAnswerToItsQuestion(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	turn := &recordedSteer{}
	leave := f.listen(&seat{member: f.worker("p-main"), channelID: f.state.ChannelID}, turn)
	args, _ := json.Marshal(map[string]any{"text": "Is this door right?", "ask": []string{"Looks good"}})
	if _, err := f.chatTools(f.state.ProjectID, f.worker("p-main"))[0].Handle(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	question := openCard(t, f.Engine, f.state.ChannelID)
	if f.hasOpenQuestion(t.Context(), f.state) {
		t.Fatal("the question holds up the project")
	}
	seen, err := f.leadChat(t.Context(), f.state, nil)
	if err != nil || !strings.Contains(seen, "Worker 1 asks the customer: Is this door right?") || !strings.Contains(seen, "Open question of Worker 1") {
		t.Fatalf("the Lead sees %s %v", seen, err)
	}
	shown, err := f.cfg.Store.ReactMessage(t.Context(), question.ID, store.Reaction{Emoji: "👍"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for len(f.wake) != 0 {
		<-f.wake
	}
	f.Reacted(t.Context(), shown, "👍")
	if len(f.wake) == 0 {
		t.Fatal("the answer waits until something else happens")
	}
	if _, err := f.handOver(t.Context(), f.state, f.waiting()); err != nil {
		t.Fatal(err)
	}
	leave()
	if len(turn.inputs) != 1 || !strings.Contains(turn.inputs[0], " “Is this door right?”): 👍") {
		t.Fatalf("heard %q", turn.inputs)
	}
}

// A worker that waits for the customer's word needs nothing from the Lead: the
// answer starts its part again, also while others still build and when the
// Lead is the one who reads it.
func TestAPartWaitsForTheAnswerToItsWorker(t *testing.T) {
	t.Parallel()
	for _, typed := range []bool{false, true} {
		f := newChatFixture(t)
		f.answer = func(string) leadTurn { return leadTurn{} }
		runEngine(t, f.Engine)
		f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
		question, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-main"), Text: "Is this door right?", Ask: []string{"Looks good"}})
		if err != nil {
			t.Fatal(err)
		}
		f.finish["p-main"] <- "I'm waiting for your OK?"
		waitFor(t, "the part to wait", func() bool {
			question, err = f.cfg.Store.Message(t.Context(), question.ID)
			return err == nil && question.Card.Blocking && len(f.waiting()) == 0
		})
		f.mu.Lock()
		if len(f.lead) != 1 {
			t.Errorf("the Lead heard of it %d times", len(f.lead))
		}
		delete(f.workers, "p-main")
		f.answer = func(string) leadTurn { return leadTurn{Answered: []string{question.ID}} }
		f.mu.Unlock()
		if typed {
			f.send("The door is fine.", "")
		} else if _, err := f.cfg.Store.QueueAnswer(t.Context(), question.ID, "press", "", "1"); err != nil {
			t.Fatal(err)
		}
		f.signal()
		f.waitFor("the worker to go on", func() bool { return f.workers["p-main"] != "" })
		context, err := os.ReadFile(filepath.Join(f.cfg.ContextDir, "project-"+safeID(f.state.ProjectID), "context.json"))
		if err != nil || !strings.Contains(string(context), map[bool]string{false: "Looks good", true: "The door is fine."}[typed]) {
			t.Fatalf("the answer isn't there: %v", err)
		}
	}
}

// A part that waits for another worker rests without a further word, until that
// part is finished, the question is answered or someone writes to its worker.
func TestAStoppedPartWaitsForAnotherOne(t *testing.T) {
	t.Parallel()
	for _, ends := range []string{"finished", "message", "answer", "last"} {
		t.Run(ends, func(t *testing.T) {
			t.Parallel()
			f := newChatFixture(t)
			f.answer = func(string) leadTurn { return leadTurn{Waiting: []partWait{{Part: "p-main", On: "p-tests"}}} }
			runEngine(t, f.Engine)
			f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
			// The other worker's turn runs on when its question is answered.
			defer f.listen(&seat{member: f.worker("p-tests"), channelID: f.state.ChannelID}, &recordedSteer{})()
			question, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-tests"), Text: "Is this door right?", Ask: []string{"Looks good"}})
			if err != nil {
				t.Fatal(err)
			}
			if ends == "last" { // only the customer can end the wait
				f.finish["p-tests"] <- "Done."
				waitFor(t, "the other part", func() bool { return f.workersDone("p-tests") })
			}
			if ends == "answer" || ends == "last" {
				f.mu.Lock()
				f.answer = func(string) leadTurn { return leadTurn{Waiting: []partWait{{Part: "p-main", On: question.ID}}} }
				f.mu.Unlock()
			}
			f.mu.Lock()
			delete(f.workers, "p-main")
			f.mu.Unlock()
			f.finish["p-main"] <- "I need the other worker's word?"
			waitFor(t, "the part to wait", func() bool {
				waits, err := f.waits(t.Context(), f.state)
				return err == nil && len(waits) == 1 && len(f.waiting()) == 0
			})
			for range 5 { // a look of the engine starts nothing
				f.signal()
				time.Sleep(20 * time.Millisecond)
			}
			f.mu.Lock()
			if len(f.lead) != 1 || f.workers["p-main"] != "" {
				t.Errorf("it goes round: %d turns of the Lead, the worker got %q", len(f.lead), f.workers["p-main"])
			}
			f.mu.Unlock()
			brief := map[string]string{"finished": "which is finished now", "message": "Take the second door.", "answer": "It is: Looks good", "last": "It is: Looks good"}[ends]
			if ends == "last" {
				waitFor(t, "the project to say so", func() bool {
					status, err := f.cfg.Store.ProjectStatus(t.Context(), f.state.ProjectID)
					return err == nil && strings.HasPrefix(status, "Waiting for your answer")
				})
			}
			switch ends {
			case "finished":
				f.finish["p-tests"] <- "Done."
			case "message":
				worker, memberErr := f.cfg.Store.Member(t.Context(), f.state.ProjectID, f.worker("p-main"))
				_, _, err = f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-tests"), To: worker.Name, Text: "Take the second door."})
				err = errors.Join(memberErr, err)
			case "answer", "last":
				_, err = f.cfg.Store.QueueAnswer(t.Context(), question.ID, "press", "", "1")
			}
			if err != nil {
				t.Fatal(err)
			}
			f.signal()
			f.waitFor("the worker to go on", func() bool { return strings.Contains(f.workers["p-main"], brief) })
			if waits, err := f.waits(t.Context(), f.state); err != nil || len(waits) != 0 {
				t.Errorf("it still waits: %v, %v", waits, err)
			}
		})
	}
}

// Parts never wait for each other in a circle, and a message to the worker
// would end the wait at once.
func TestWhatAStoppedPartCanWaitFor(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	ctx, s := t.Context(), f.state
	main, tests := s.Plan.Parts[0].ID, s.Plan.Parts[1].ID
	if err := f.partStopped(ctx, s, partResult{part: s.Plan.Parts[0], err: errBlocked}); err != nil {
		t.Fatal(err)
	}
	member, err := f.cfg.Store.SetPartWorker(ctx, s.ProjectID, s.partID(main), false, "codex", "gpt-main", "low")
	if err != nil {
		t.Fatal(err)
	}
	try := func(out leadTurn) error { return f.settled(ctx, s, out, f.waiting()) }
	on := func(id string) leadTurn { return leadTurn{Waiting: []partWait{{Part: main, On: id}}} }
	if err := try(on(tests)); err != nil {
		t.Fatalf("it can't wait for an unfinished part: %v", err)
	}
	told := on(tests)
	told.Replies = []reply{{To: []string{strings.ToLower(member.Name)}, Text: "Wait for the tests."}}
	for what, out := range map[string]leadTurn{"itself": on(main), "nothing": on("p-none"), "a part and a message": told,
		"a part that runs": {Waiting: []partWait{{Part: tests, On: main}, {Part: main, On: tests}}}} {
		if try(out) == nil {
			t.Errorf("it waits for %s", what)
		}
	}
	s.Plan.Parts[1].Dependencies = []string{main}
	if try(on(tests)) == nil {
		t.Error("it waits for a part that builds on it")
	}
	s.Plan.Parts[1].Dependencies = nil
	s.Completed[tests] = partReceipt{ID: tests}
	// When only the customer can end it, the project says so.
	question, _, err := f.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: f.worker("p-tests"), Text: "Is this door right?", Ask: []string{"Looks good"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(try(on(question.ID)), f.applyLead(ctx, s, on(question.ID), leadSource{key: "test", messages: f.waiting()})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.Store.Send(ctx, store.SendInput{ClientID: "status", ChannelID: s.ChannelID, Text: "/status", Skill: "status", TargetMemberID: member.ID}); err != nil {
		t.Fatal(err)
	}
	if !f.hasOpenQuestion(ctx, s) {
		t.Error("the project doesn't wait for the answer")
	}
	// The customer was quicker than the Lead.
	if _, err := f.cfg.Store.QueueAnswer(ctx, question.ID, "press", "", "1"); err != nil {
		t.Fatal(err)
	}
	if f.hasOpenQuestion(ctx, s) {
		t.Error("it waits for an answer that is there")
	}
	if err := f.partStopped(ctx, s, partResult{part: s.Plan.Parts[0], err: errBlocked}); err != nil {
		t.Fatal(err)
	}
	if err := try(on(question.ID)); err != nil {
		t.Errorf("the answer came while the Lead decided: %v", err)
	}
	// So was a Pause, and a question can go without an answer.
	closed, _, err := f.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: member.ID, Text: "Is this roof right?", Ask: []string{"Looks good"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := try(leadTurn{}); err != nil {
		t.Errorf("a /status for the worker counts as the Lead's word: %v", err)
	}
	if !f.hasOpenQuestion(ctx, s) {
		t.Error("the part doesn't wait for its own question")
	}
	before, err := f.cfg.Store.ProjectStatus(ctx, s.ProjectID)
	s.Control = "pause"
	err = errors.Join(err, f.showRest(ctx, s))
	if after, statusErr := f.cfg.Store.ProjectStatus(ctx, s.ProjectID); err != nil || statusErr != nil || after != before {
		t.Errorf("a paused project shows %q instead of %q: %v, %v", after, before, err, statusErr)
	}
	if err := f.cfg.Store.CloseQuestion(ctx, closed.ID, "No longer needed."); err != nil {
		t.Fatal(err)
	}
	if told := f.came(ctx, s, closed.ID); !strings.Contains(told, "closed without one") {
		t.Errorf("the worker takes the app's note for an answer: %q", told)
	}
}

// An agent attaches files from its folder and its TMPDIR. They are in the chat
// for good, and other agents open them by the path they read.
func TestAgentsAttachFilesToTheirMessages(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	runningWorker(t, f.Engine, f.state, "codex", "gpt-main")
	place := workplace{folders: []string{t.TempDir()}, temp: t.TempDir()}
	for path, data := range map[string]string{"shots/after.png": string(imageFixturePNG(t)), ".env": "KEY=1", "a/.config/token": "secret"} {
		path = filepath.Join(place.folders[0], path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(data), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	outside, times := filepath.Join(t.TempDir(), "other.txt"), filepath.Join(place.temp, "times.csv")
	if err := errors.Join(os.WriteFile(outside, nil, 0o600), os.WriteFile(times, []byte("9:00,free"), 0o600), os.Symlink(outside, filepath.Join(place.folders[0], "link.txt"))); err != nil {
		t.Fatal(err)
	}
	post := func(files ...string) error {
		args, err := json.Marshal(map[string]any{"text": "Free days are green now.", "files": files})
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.chatTools(f.state.ProjectID, f.worker("p-main"))[0].Handle(context.WithValue(t.Context(), workplaceKey{}, place), args)
		return err
	}
	for _, refused := range []string{outside, "../" + filepath.Base(place.temp) + "/times.csv", "link.txt", "./.env", "a/.config/token", "shots", "missing.png"} {
		if err := post(refused); err == nil {
			t.Errorf("%s was attached", refused)
		}
	}
	if chat := f.read(); chat != "" {
		t.Fatalf("a message without its file was posted: %s", chat)
	}
	if err := post("./shots/after.png", "$TMPDIR/times.csv"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.RemoveAll(place.folders[0]), os.RemoveAll(place.temp)); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{string(imageFixturePNG(t)), "9:00,free"} {
		path, _, _ := strings.Cut(strings.Split(f.read(), "[attached: ")[i+1], "]")
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("another agent can't open %q: %v", path, err)
		}
	}
}

func TestAnAgentsQuestionWakesTheIdleLead(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.answer = func(string) leadTurn {
		return leadTurn{Replies: []reply{{To: []string{"Worker 1", "Worker 2"}, Text: "Half hours, from nine.", Detail: "slot=30"}}}
	}
	ctx := runEngine(t, f.Engine)
	f.waitFor("both workers", func() bool { return len(f.workers) == 2 })
	tools := f.chatTools(f.state.ProjectID, f.worker("p-main"))
	call := func(tool int, args string) (string, error) { return tools[tool].Handle(ctx, json.RawMessage(args)) }
	if _, err := call(0, `{"text":"I start with the calendar."}`); err != nil {
		t.Fatal(err)
	}
	if pending := f.waiting(); len(pending) != 0 {
		t.Fatalf("an update waits for an agent: %+v", pending)
	}
	if _, err := call(0, `{"to":["Worker 9"],"text":"Hello"}`); err == nil || !strings.Contains(err.Error(), "Worker 2") {
		t.Fatalf("an unknown name wasn't answered with the members: %v", err)
	}
	if told, err := call(0, `{"to":["Lead","Worker 9"],"text":"Which times can be booked?"}`); err != nil || !strings.Contains(told, "Worker 9 didn't get it") {
		t.Fatalf("one wrong name among several: %q %v", told, err)
	}
	f.waitFor("the Lead's answer", func() bool {
		log := f.read()
		return strings.Contains(log, "Lead → Worker 1: Half hours, from nine. [detail: slot=30]") && strings.Contains(log, "Lead → Worker 2: Half hours, from nine. [detail: slot=30]")
	})
	log, err := call(1, `{"find":"half hours"}`)
	if err != nil || !strings.Contains(log, "Half hours, from nine.") || strings.Contains(log, "calendar") || !strings.Contains(log, "Worker 2 (Test errors)") {
		t.Fatalf("looking something up in the chat: %v\n%s", err, log)
	}
}

// A running turn has the servers it was opened with, so the news that the
// project can use another one waits for a turn that has it.
func TestANewConnectionGetsALeadTurnThatHasIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newChatFixture(t)
	turn := &recordedSteer{}
	defer f.listen(f.takeLead(f.state), turn)()
	servers, err := f.cfg.Store.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"levels": {Command: "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.Store.UpdateProjectSettings(ctx, f.state.ProjectID, nil, map[string]store.MCPRoles{servers[0].ID: {Lead: true}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if talk, err := f.handOver(ctx, f.state, f.waiting()); err != nil || !talk || len(turn.inputs) != 0 {
		t.Fatalf("talk=%v err=%v; the running turn heard %q", talk, err, turn.inputs)
	}
}

func TestAMessageDuringALeadTurnGoesIntoIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newChatFixture(t)
	at := f.takeLead(f.state)
	turn := &recordedSteer{}
	leave := f.listen(at, turn)
	message := f.send("One more thing", "")
	if talk, err := f.handOver(ctx, f.state, f.waiting()); err != nil || talk {
		t.Fatalf("the message asks for another turn: %v %v", talk, err)
	}
	leave()
	if len(turn.inputs) != 1 || !strings.Contains(turn.inputs[0], "Customer: One more thing") {
		t.Fatalf("the turn heard %q", turn.inputs)
	}
	// It is handled only with the turn's result. A turn that fails leaves it.
	if pending := f.waiting(); len(pending) != 1 || pending[0].ID != message.ID {
		t.Fatalf("handled before the turn's result: %+v", pending)
	}
	f.leave(at)
	if talk, err := f.handOver(ctx, f.state, f.waiting()); err != nil || !talk {
		t.Fatalf("the message was lost with the turn: %v %v", talk, err)
	}
}

func TestAMessageWaitsForAnAnswerOverAFailedTurnAndARestart(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.send("Are you there?", "")
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := f.talk(stopped, f.takeLead(f.state)); err == nil {
		t.Fatal("a stopped turn reported an answer")
	}
	if len(f.waiting()) != 1 {
		t.Fatal("the message was lost when the app stopped")
	}
	runEngine(t, f.Engine)
	waitFor(t, "the answer after a start", func() bool { return len(f.waiting()) == 0 })
	if chat := f.read(); strings.Count(chat, "It goes well.") != 1 {
		t.Fatalf("not answered once:\n%s", chat)
	}
}

func TestTheLeadIsOutOfAllowanceUntilAKnownTime(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	f.cfg.Runner = limitedLead{reset: reset}
	f.send("How far are you?", "")
	var rest *leadRests
	for range 2 {
		if err := answerChat(t, f.Engine, f.state); !errors.As(err, &rest) || !rest.until.Equal(reset) {
			t.Fatalf("the limit isn't a wait until the reset: %v", err)
		}
	}
	messages, err := f.cfg.Store.FilterMessages(t.Context(), f.state.ChannelID, "", false, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	told := 0
	for _, message := range messages {
		if strings.Contains(message.Text, "used up its allowance") {
			told++
		}
	}
	if told != 1 || len(f.waiting()) != 1 {
		t.Fatalf("told the customer %d times, %d messages wait", told, len(f.waiting()))
	}
}

func TestOnlyPasswordsAndKeysAreHidden(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	long := strings.Repeat("Open /Users/me/site or run npm start, see https://example.com/a?b=1. ", 30)
	for text, want := range map[string]string{
		strings.TrimSpace(long):                                        strings.TrimSpace(long),
		"The password is hunter22, use it once.":                       "The password is [hidden], use it once.",
		"I got ghp_abcdefghijklmnopqrstuvwx from you.":                 "I got [hidden] from you.",
		"Try http://127.0.0.1:3000/owner now.":                         "Try http://127.0.0.1:3000/owner now.",
		"It is at https://me:s3cretpass@example.com/shop today.":       "It is at https://me:[hidden]@example.com/shop today.",
		"Saved API_KEY=abc123def456 for the map.":                      "Saved API_KEY=[hidden] for the map.",
		"The password field takes 12 characters. The key is on page 2": "The password field takes 12 characters. The key is on page 2",
	} {
		if _, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-main"), ClientID: want, Text: text}); err != nil {
			t.Fatal(err)
		}
		if chat := f.read(); !strings.Contains(chat, "Worker 1: "+want) {
			t.Fatalf("want %q in:\n%s", want, chat)
		}
	}
}

func TestShortUpdatesAreOneLineOfGuidance(t *testing.T) {
	t.Parallel()
	e, _, _ := checkedDelivery(t)
	brief := "brief"
	before := e.chatGuidance(t.Context())
	if _, err := e.cfg.Store.UpdateSettingsWithCatalog(t.Context(), store.SettingsPatch{Chatter: &brief}, nil); err != nil {
		t.Fatal(err)
	}
	if after := e.chatGuidance(t.Context()); strings.Contains(before, "short updates") || !strings.Contains(after, "short updates") {
		t.Fatalf("the setting doesn't reach the agents:\n%s", after)
	}
}

// The Lead looks through the chat's files with what the customer said to
// them, and sends a selection as one message with one download.
func TestTheLeadCollectsWhatTheCustomerApproved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newChatFixture(t)
	db, project := f.cfg.Store, f.state.ProjectID
	runningWorker(t, f.Engine, f.state, "codex", "gpt-main")
	picture := func(name string, ask ...string) store.Message {
		file, err := store.NewWorkerAttachment(name, imageFixturePNG(t))
		if err != nil {
			t.Fatal(err)
		}
		message, _, err := f.say(ctx, store.ChatPost{ProjectID: project, From: f.worker("p-main"), Text: "Here is " + name, Files: []store.WorkerAttachment{file}, Ask: ask})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	old, asked := picture("door-1.png"), picture("door-2.png", "Looks good", "Change it")
	f.send("I like the first one more.", "") // without Reply
	if _, _, err := f.say(ctx, store.ChatPost{ProjectID: project, From: f.worker("p-main"), Text: "Something else."}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.QueueAnswer(ctx, asked.ID, "yes", "", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReactMessage(ctx, old.ID, store.Reaction{Emoji: "👎"}, true); err != nil {
		t.Fatal(err)
	}
	call := func(name string, args map[string]any) (string, error) {
		tools := f.leadTools(ctx, f.state)
		data, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return tools[slices.IndexFunc(tools, func(tool mcpproxy.Internal) bool { return tool.Name == name })].Handle(ctx, data)
	}
	log, err := call("read_chat", map[string]any{"files": true})
	if err != nil || strings.Contains(log, "Something else") || !strings.Contains(log, "[👎 from the customer]") || !strings.Contains(log, "I like the first one more.") ||
		!strings.Contains(log, fmt.Sprintf("(about #%d from %s “Here is door-2.png”): Looks good", asked.Seq, asked.Author.Name)) {
		t.Fatalf("the chat's files: %s %v", log, err)
	}
	if log, err = call("read_chat", map[string]any{"files": true, "before": asked.Seq}); err != nil || strings.Contains(log, "door-2.png") || !strings.Contains(log, "door-1.png") {
		t.Fatalf("further back: %s %v", log, err)
	}
	send := func(path string) error {
		_, err := call("send_collection", map[string]any{"text": "What you approved.", "files": []any{map[string]any{"path": path, "name": "The front door"}}})
		return err
	}
	if err := send("/elsewhere/door.png"); err == nil {
		t.Fatal("a file that isn't in the chat was collected")
	}
	if err := send(f.keptFile(project, asked.Attachments[0])); err != nil {
		t.Fatal(err)
	}
	messages, err := db.FilterMessages(ctx, f.state.ChannelID, "", false, 0, 1)
	if err != nil || len(messages) != 1 || len(messages[0].Collection) != 1 || len(messages[0].Attachments) != 0 {
		t.Fatalf("the collection: %+v %v", messages, err)
	}
	want := asked.Attachments[0]
	want.Name = "The front door.png"
	if messages[0].Collection[0] != want || messages[0].Author.Kind != "lead" {
		t.Fatalf("collected %+v by %+v, want %+v", messages[0].Collection[0], messages[0].Author, want)
	}
}
