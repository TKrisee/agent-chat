package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

// How a message reaches its agent. The database is the queue: a message
// waits there until the agent it is for has it, also over a restart.
//
//   - A worker or the Lead in a running turn gets it at its next step. A command
//     of the app's that runs then goes on by itself, so that step comes at once.
//   - A worker that isn't running gets it with its assignment.
//   - Every other message is the Lead's, which answers in a turn of its own
//     (talk.go), beside whatever the project does.

// steerer is a running provider turn that takes input at its next step.
type steerer interface {
	Steer(context.Context, string) error
}

// seat is a member at work. The messages it has heard count as handled once
// what came of them is saved.
type seat struct {
	member, name, channelID string
	commands                *mcpproxy.Background // which a message sets aside
	heard                   []store.Message      // guarded by activeMu while a turn runs
	giving                  sync.WaitGroup
}

type seatKey struct{}

// liveTurn is a running turn and the messages offered to it. The rest is for
// checkIn: the agent's last sign of life, since when it hasn't taken the app's
// question, and whether the customer knows that.
type liveTurn struct {
	*seat
	turn         steerer
	offered      map[string]bool
	spoke, asked time.Time
	began        time.Time
	mute         bool
}

// steer hands text to the turn at its next step, which a command of the app's
// doesn't hold up.
func (l *liveTurn) steer(ctx context.Context, text string) error {
	defer l.commands.Message()()
	return l.turn.Steer(ctx, text)
}

// listen makes the turn take its member's messages until the returned
// function is called. That one waits for messages still on their way.
func (e *Engine) listen(at *seat, turn steerer) func() {
	e.activeMu.Lock()
	e.live[at.member] = &liveTurn{seat: at, turn: turn, offered: map[string]bool{}, spoke: time.Now(), began: time.Now()}
	e.activeMu.Unlock()
	e.signal()
	return func() {
		e.activeMu.Lock()
		delete(e.live, at.member)
		e.activeMu.Unlock()
		at.giving.Wait()
		e.signal()
	}
}

// takeLead gives out the Lead's seat, one at a time in a project: to the
// project's own work, or to a talk. It returns nil while the seat is taken.
func (e *Engine) takeLead(s *projectState) *seat {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if e.seats[s.ChannelID] {
		return nil
	}
	e.seats[s.ChannelID] = true
	return &seat{member: leadID(s.ProjectID), name: "Lead", channelID: s.ChannelID, commands: new(mcpproxy.Background)}
}

// leave frees the Lead's seat. Messages it heard that aren't handled by now
// wait for the Lead again.
func (e *Engine) leave(at *seat) {
	e.letGo(at.heard...)
	e.activeMu.Lock()
	delete(e.seats, at.channelID)
	e.wakeBuild(at.channelID)
	e.activeMu.Unlock()
	e.signal()
}

// letGo makes messages wait again, unless they are handled.
func (e *Engine) letGo(messages ...store.Message) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	for _, message := range messages {
		delete(e.given, message.ID)
	}
}

// addressee is the member who gets a message: the worker it names while that
// worker's part is unfinished, and otherwise the Lead. The Lead also gets the
// customer's messages to a worker who can't go on: the work is stopped or
// paused, or the part waits for an answer.
func (s *projectState) addressee(message store.Message) string {
	byCustomer := message.Author.Kind == "operator"
	if byCustomer && (s.Control != "" || s.paused() || s.allHeld) {
		return leadID(s.ProjectID)
	}
	for _, part := range s.Plan.Parts {
		id := workerID(store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID))
		if _, done := s.Completed[part.ID]; id == message.TargetMemberID && !done && !s.Done && !(byCustomer && slices.Contains(s.held, part.ID)) {
			return id
		}
	}
	return leadID(s.ProjectID)
}

// handOver gives a project's waiting messages to the turns that run, and
// reports whether some wait for a turn of the Lead.
func (e *Engine) handOver(ctx context.Context, s *projectState, messages []store.Message) (bool, error) {
	lead, talk := leadID(s.ProjectID), false
	for _, message := range messages {
		member := s.addressee(message)
		e.activeMu.Lock()
		live := e.live[member]
		if member == lead && (message.Skill != "" || message.Author.Kind == "app") {
			live = nil // a turn that opens with the skill, or with the server the app names
		}
		switch {
		case e.given[message.ID]:
		case live == nil && member == lead:
			talk = true
		case live == nil:
			e.wakeBuild(s.ChannelID) // it may be what the member's part waits for
		case !live.offered[message.ID]:
			e.wakeBuild(s.ChannelID) // another part may wait for this answer
			e.given[message.ID], live.offered[message.ID] = true, true
			live.giving.Go(func() { e.give(ctx, s, live, message) })
		}
		e.activeMu.Unlock()
	}
	return talk, nil
}

// give hands one message to a running turn. A turn that ends first leaves it
// waiting. A worker's message is handled then; the Lead's is once its result
// is saved, because that can carry the answer or a new plan.
func (e *Engine) give(ctx context.Context, s *projectState, live *liveTurn, message store.Message) {
	defer e.signal()
	_, text, err := e.invocation(ctx, message)
	if err != nil {
		_ = e.rejectSkillCommand(ctx, message, err)
		return
	}
	then := "Answer the sender now with " + postTool + ", if it needs an answer: in a sentence or two, or with only an emoji on their message when that says it all. Then go on with your work and take the message into account."
	if live.member == leadID(s.ProjectID) {
		then += " If it changes the plan or answers an open question, say so in this turn's result."
	}
	e.activeMu.Lock()
	_, answered := e.unheard[message.ID]
	e.activeMu.Unlock()
	patient := ctx
	if live.member == leadID(s.ProjectID) && message.Author.Kind == "operator" && !answered {
		var stop context.CancelFunc
		patient, stop = context.WithTimeout(ctx, e.patience)
		defer stop()
	}
	err = live.steer(patient, "A message for you in the project chat:\n"+e.leadLine(ctx, s, message, text)+"\n\n"+then)
	if err != nil && patient.Err() != nil && ctx.Err() == nil {
		e.activeMu.Lock()
		e.unheard[message.ID] = true
		delete(live.offered, message.ID)
		e.activeMu.Unlock()
		return // answerOnce answers it, and then it is offered again
	}
	if err == nil && live.member != leadID(s.ProjectID) {
		err = e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	if err != nil {
		e.letGo(message)
		return
	}
	e.activeMu.Lock()
	live.heard = append(live.heard, message)
	e.activeMu.Unlock()
}

// isUnheard reports a message of the customer's that a busy Lead didn't hear
// in time: it thinks or writes, for minutes when it plans.
func (e *Engine) isUnheard(message store.Message) bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	return e.unheard[message.ID]
}

// leadLine is a message as an agent reads it, with what the Lead has already
// answered to it.
func (e *Engine) leadLine(ctx context.Context, s *projectState, message store.Message, text string) string {
	line := e.chatLine(ctx, s.ProjectID, message, text)
	if said, err := e.cfg.Store.AnswerTo(ctx, message.ID, leadID(s.ProjectID)); err == nil && said != "" {
		line += "\n(You have already answered this: “" + said + "” Don't say it again, only what is new. Do what the message still asks for.)"
	}
	return line
}

// Reacted tells the agents at work that the customer put an emoji on a message:
// the one who wrote it, and the Lead. The others see it when they read the chat.
// What the customer wrote about that message comes along: it may have gone to the
// Lead alone, and the author would ask what they mean.
func (e *Engine) Reacted(ctx context.Context, on store.Message, emoji string) {
	if on.Card.AgentQuestion() && on.Card.Answered == emoji {
		e.signal() // the answer to their question reaches them as a message
		return
	}
	meant := "When the message has more than one thing in it and you can't tell which they mean, ask them in a sentence."
	if wrote, err := e.cfg.Store.AnswerTo(ctx, on.ID, store.OperatorID); err == nil && wrote != "" {
		meant = "They also wrote about that message: “" + wrote + "” Don't ask them what they have said there."
	}
	what := fmt.Sprintf("The customer put %s on message #%d in the project chat, which %s wrote: %s\n\nTake it as if they had said it in words, but don't answer it. "+
		"When it goes against what you are doing or were told to do next, stop that and tell whoever decides it. %s", emoji, on.Seq, on.Author.Name, on.Text, meant)
	channel, err := e.cfg.Store.ProjectChannel(ctx, on.ChannelID)
	if err != nil {
		return // the Shop has no agents at work
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	for _, live := range e.live {
		if live.channelID == channel && (live.member == on.Author.ID || live.name == "Lead") {
			live.giving.Go(func() { _ = live.steer(ctx, what) })
		}
	}
}

// forLead takes the messages that wait for the Lead, for a turn that starts
// now. A skill command is read alone; others that came together are read
// together.
func (e *Engine) forLead(ctx context.Context, s *projectState, at *seat) error {
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return err
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	for _, message := range pending {
		if message.ChannelID != s.ChannelID || !message.ForAgent() || isNonWorkInput(message) || e.given[message.ID] ||
			s.addressee(message) != at.member {
			continue
		}
		if message.Skill != "" && len(at.heard) != 0 {
			continue
		}
		e.given[message.ID] = true
		at.heard = append(at.heard, message)
		if message.Skill != "" {
			break
		}
	}
	return nil
}

// inputQueued returns errInputPending while a message or a decision waits
// that can change the work, so the Lead sees it before the work goes on.
func (e *Engine) inputQueued(ctx context.Context, s *projectState) error {
	inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return err
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if e.seats[s.ChannelID] || len(e.handed[s.ChannelID]) != 0 || slices.ContainsFunc(inputs, func(message store.Message) bool {
		return message.ChannelID == s.ChannelID && !isNonWorkInput(message) && (!e.given[message.ID] || e.unheard[message.ID]) &&
			(!message.ForAgent() || s.addressee(message) == leadID(s.ProjectID))
	}) {
		return errInputPending
	}
	return nil
}

// stateChange changes a project's saved state. Only the project's one job
// writes that: a running build applies the change between two of its steps,
// and otherwise the change is a job of its own.
type stateChange func(context.Context, *projectState) error

// hand passes a change to the project's job. Other work than a build stops
// for it, as for Stop, and goes on from its saved state afterwards.
func (e *Engine) hand(channelID string, change stateChange) {
	e.activeMu.Lock()
	e.handed[channelID] = append(e.handed[channelID], change)
	building := e.wakeBuild(channelID)
	e.activeMu.Unlock()
	if !building {
		e.preempt(channelID, "stop")
	}
	e.signal()
}

// applyHanded applies the changes that wait for the project's job.
func (e *Engine) applyHanded(ctx context.Context, s *projectState) error {
	e.activeMu.Lock()
	changes := e.handed[s.ChannelID]
	delete(e.handed, s.ChannelID)
	e.activeMu.Unlock()
	var failures error
	for _, change := range changes {
		failures = errors.Join(failures, change(ctx, s))
	}
	return failures
}

// openBuild lets changes reach a running build through the channel it
// returns, until the build calls the function.
func (e *Engine) openBuild(channelID string) (<-chan struct{}, func()) {
	wake := make(chan struct{}, 1)
	wake <- struct{}{} // covers a change handed over before
	e.activeMu.Lock()
	e.builds[channelID] = wake
	e.activeMu.Unlock()
	return wake, func() {
		e.activeMu.Lock()
		delete(e.builds, channelID)
		e.activeMu.Unlock()
	}
}

// wakeBuild tells a running build to look again, and reports whether one
// runs. The caller holds activeMu.
func (e *Engine) wakeBuild(channelID string) bool {
	wake, building := e.builds[channelID]
	select {
	case wake <- struct{}{}:
	default:
	}
	return building
}

// toBuild has a running build act on a message, and reports whether one took
// it.
func (e *Engine) toBuild(s *projectState, message store.Message, act stateChange) bool {
	e.activeMu.Lock()
	_, building := e.builds[s.ChannelID]
	given := e.given[message.ID]
	e.given[message.ID] = given || building
	e.activeMu.Unlock()
	if building && !given {
		e.hand(s.ChannelID, func(ctx context.Context, s *projectState) error {
			err := act(ctx, s)
			if err != nil {
				e.letGo(message)
			}
			return err
		})
	}
	return building || given
}
