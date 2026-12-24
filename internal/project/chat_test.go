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
	"testing"
	"time"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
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
	stopped map[string]bool        // workers whose turn was cancelled
	finish  map[string]chan string // ends a part's worker turn with a message
	answer  func(prompt string) leadTurn
}

func newChatFixture(t *testing.T, parts ...string) *chatFixture {
	t.Helper()
	e, state, _ := checkedDelivery(t)
	f := &chatFixture{Engine: e, t: t, state: state, workers: map[string]string{}, stopped: map[string]bool{}, finish: map[string]chan string{}}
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
				return jsonTurn(answer(turn.Input))
			}
			for id, finish := range f.finish {
				if strings.Contains(turn.Input, "Your part is "+id+" ") {
					f.mu.Lock()
					f.workers[id] = turn.Input
					f.mu.Unlock()
					select {
					case message := <-finish:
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
	next.Parts = slices.Clone(next.Parts)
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
	next.Changes = planChanges{Keep: []string{"p-main", "p-tests"}}
	reminders := milestone{Number: 2, Title: "Reminders", Requirements: []string{"r-reminders"}, TryIt: "Wait a day"}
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
		return err == nil && len(snapshot.Milestones) == 2 && snapshot.Milestones[1].Title == "Reminders"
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
	for _, done := range leave {
		done()
	}
	for _, turn := range []*recordedSteer{author, lead} {
		if len(turn.inputs) != 1 || !strings.Contains(turn.inputs[0], "👍") || !strings.Contains(turn.inputs[0], "Here is your logo.") {
			t.Errorf("heard %q", turn.inputs)
		}
	}
	if len(other.inputs) != 0 {
		t.Errorf("the other worker was interrupted: %q", other.inputs)
	}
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
	if want := fmt.Sprintf("#%d Customer: Make it blue. [👍 from Lead] [😄 from Worker 1]", wish.Seq); err != nil || !strings.HasPrefix(log, want) || strings.Contains(log, "Lead: ") {
		t.Fatalf("chat: %s %v", log, err)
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
