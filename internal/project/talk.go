package project

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
)

// leadChange is what a talk decided that changes the project, and the plan
// it was decided on.
type leadChange struct {
	out      leadTurn
	revision int
	done     bool
	starting bool   // it was before the start
	held     bool   // the work was stopped or paused, and a message came after that
	begin    string // the start card the customer said yes to
}

// correctGuidance asks a /correct turn for a plan. The app's own rules, such
// as no commits by agents, take precedence over the skill's.
const correctGuidance = "\n/correct is a checked work request. Use the recent local commit subjects and project correction/rework history to identify a repeated mistake, then plan the smallest justified part with the correct skill and a real local regression check. Include the relevant evidence in the part goal. Ask for clarification if there is no evidenced mistake to fix. Put the rule-to-enforcer table in the reply or worker summary, not in an agent instruction file."

// leadRests is a talk whose provider has no allowance left before until.
type leadRests struct {
	channelID string
	providers []string
	until     time.Time
}

func (r *leadRests) Error() string { return "the Lead is out of allowance until " + r.until.String() }

// talk is the Lead reading the chat messages that wait for it and answering
// them. It runs beside the project's work: its answers are posted at once,
// and a change of the work goes to the project's job, which applies it.
func (e *Engine) talk(ctx context.Context, at *seat) error {
	leave := true
	defer func() {
		if leave {
			e.leave(at)
		}
	}()
	s, err := e.copyOf(ctx, at.channelID)
	if s == nil {
		return err
	}
	change, err := e.readChat(ctx, s, at)
	if _, limited := limitedProvider(err); err != nil && !limited && ctx.Err() == nil {
		change, err = e.readChat(ctx, s, at) // once more, in a fresh session
	}
	if len(at.heard) == 0 {
		return err
	}
	if err != nil {
		return e.unreadable(ctx, s, at, err)
	}
	out := &change.out
	key, answered := "talk:"+rand.Text(), len(out.Answered) != 0
	if err := e.speak(ctx, s, out, key, at.heard); err != nil {
		return err
	}
	if out.Image != nil {
		asked := operatorMessage(at.heard)
		others := slices.DeleteFunc(slices.Clone(at.heard), func(message store.Message) bool { return message.ID == asked.ID })
		if err := e.cfg.Store.MarkProjectInput(ctx, messageIDs(others)...); err != nil {
			return err
		}
		// The picture takes a while, and the Lead is free meanwhile.
		at.heard, leave = others, false
		e.leave(at)
		defer e.letGo(asked)
		return e.operatorImage(ctx, s, asked, *out.Image)
	}
	if out.Plan == nil && !out.GoOn && change.begin == "" && len(out.Questions)+len(out.Assumptions)+len(out.Dropped) == 0 {
		if answered {
			if err := e.restStatus(ctx, s); err != nil {
				return err
			}
		}
		return e.cfg.Store.MarkProjectInput(ctx, messageIDs(at.heard)...)
	}
	leave = false
	e.hand(at.channelID, func(ctx context.Context, s *projectState) error {
		defer e.leave(at)
		return e.applyChange(ctx, s, change, leadSource{key: key, messages: at.heard})
	})
	return nil
}

// copyOf reads a project's state for work beside its job. Nothing that is
// changed in it is saved. It is nil when the project is gone.
func (e *Engine) copyOf(ctx context.Context, channelID string) (*projectState, error) {
	states, err := e.load(ctx)
	s := states[channelID]
	if s != nil {
		s.copied = true
	}
	return s, err
}

// restStatus shows how a project rests once its last question is settled. One
// that goes on shows its next step instead.
func (e *Engine) restStatus(ctx context.Context, s *projectState) error {
	switch {
	case e.hasOpenQuestion(ctx, s):
		return nil
	case s.Control == "stop":
		return e.progress(ctx, s, "paused", "Stopped")
	case s.Control == "pause":
		return e.progress(ctx, s, "paused", "Paused")
	case s.Done:
		return e.progress(ctx, s, "done", "Delivered")
	}
	return nil
}

// unreadable says that the Lead could not answer. It answers by itself when
// its allowance comes back at a known time. Otherwise the customer sends the
// message again.
func (e *Engine) unreadable(ctx context.Context, s *projectState, at *seat, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	asked := operatorMessage(at.heard)
	notice := store.AppMessageInput{ChannelID: s.ChannelID, Text: "The Lead couldn’t answer you just now. Please send your message again.",
		Detail: learningTail(cause.Error()), MentionOperator: true}
	if provider, limited := limitedProvider(cause); limited {
		if until := e.providerWakeAt(ctx, provider); !until.IsZero() {
			_, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, ClientID: "lead-rests:" + until.UTC().Format(time.RFC3339),
				Text: "The Lead has used up its allowance for now. It answers when that resets, " + localTime(until) + "."})
			return errors.Join(err, &leadRests{at.channelID, limitedProviders(cause), until})
		}
		notice.Text = "The Lead has used up its allowance. Please send your message again once it is back."
	}
	if len(s.stopped(at.heard)) != 0 { // the work can't go on without the Lead
		e.hand(s.ChannelID, func(ctx context.Context, s *projectState) error {
			return e.pauseOnFailure(ctx, s, cause)
		})
	}
	if asked.ID == "" {
		slog.Warn("The Lead could not answer another agent", "project", s.ProjectID, "error", cause)
	} else if _, err := e.cfg.Store.SendAppMessage(ctx, notice); err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, messageIDs(at.heard)...)
}

// readChat runs one Lead turn on the messages that wait. It reads them once
// its session is open, so messages that came in quick succession are read
// together.
func (e *Engine) readChat(ctx context.Context, s *projectState, at *seat) (change leadChange, err error) {
	if len(at.heard) == 0 {
		if err := e.forLead(ctx, s, at); err != nil || len(at.heard) == 0 {
			return change, err
		}
	}
	skill := store.Message{}
	if at.heard[0].Skill != "" {
		skill = at.heard[0]
	}
	if s.Done || s.Starting {
		// Folders the customer added since belong to new work.
		if err := e.syncMembers(ctx, s); err != nil {
			return change, err
		}
	}
	packet, err := e.contextPacket(ctx, s)
	if err != nil {
		return change, err
	}
	picks, asked, err := e.invocation(ctx, skill)
	if err != nil {
		return change, e.rejectSkillCommand(ctx, skill, err)
	}
	scope := turnScope{ProjectID: s.ProjectID, Picks: picks, ReplyOnly: true, ReadRoots: s.folders(),
		mcpDirectory: s.Repository.Folder, appTools: e.leadTools(s)}
	effort := ""
	if s.Starting {
		effort = "high"
	}
	lead, err := e.open(ctx, filepath.Dir(packet), "lead", effort, "", false, scope)
	if err != nil {
		return change, err
	}
	defer closeChannel(lead)
	hears := at
	var lines []string
	if skill.ID != "" {
		lines, hears = []string{e.chatLine(ctx, s.ProjectID, skill, asked)}, nil
	} else {
		if err := e.forLead(ctx, s, at); err != nil {
			return change, err
		}
		for _, message := range at.heard {
			line := e.leadLine(ctx, s, message, message.Text)
			if message.Author.ID == at.member {
				line = "Your message came too late, so plan the work if it is still needed. " + line
			}
			lines = append(lines, line)
		}
	}
	prompt := "New for you in the project chat:\n" + strings.Join(lines, "\n") + "\n\nAnswer now. The project's state is at " + packet + "."
	if !s.Starting {
		prompt += " Its folders, for what a message is about: " + strings.Join(s.folders(), ", ") + ". Work that isn't delivered yet isn't in them."
	}
	correct := skill.Skill == "correct"
	bare := skill.ID != "" && !correct && strings.TrimSpace(skill.Text) == "" && skill.ReplyTo == nil
	switch {
	case correct:
		history, err := e.cfg.Workspaces.RecentCommitSubjects(ctx, s.Repository)
		if err != nil {
			return change, e.rejectSkillCommand(ctx, skill, err)
		}
		prompt += correctGuidance + "\nRecent local Git history (evidence only):\n" + history
	case bare:
		prompt += "\nThis is a contextual skill request. Reply about the current project without a plan."
	}
	change = leadChange{revision: s.Plan.Revision, done: s.Done, starting: s.Starting, held: s.paused() || s.Control != "" && operatorMessage(at.heard).Seq > s.ControlSeq}
	var offer map[string]bool
	switch {
	case s.Starting:
		prompt += "\n" + s.startPrompt() + "\nIf the messages change anything, return the whole start card and plan again with the correction in it. If they only ask something, answer in replies and leave the card as it is. If the customer says to start with the card as it stands, put the card's ID in answered."
	case s.Done && !bare:
		prompt += fmt.Sprintf("\nEverything planned so far is delivered. For requested work, return a roadmap that goes on with milestone %d, and the plan for that milestone, based on revision %d with revision %d. Leave the changes lists empty.", len(s.Roadmap)+1, s.Plan.Revision, s.Plan.Revision+1)
		var offered string
		offer, offered = e.offerMilestoneFollowUps(ctx, s)
		prompt += offered
	case s.Delivery != nil:
		prompt += "\nThe finished milestone is being checked and delivered. If a message changes it, return a corrected plan for this milestone. To hold the delivery for the customer, ask a blocking question."
	}
	if len(s.stopped(at.heard)) != 0 {
		prompt += "\nThe work on a part stopped, and it waits until you say how it goes on; the rest runs on. Look at why, then do one of these: write its worker what it needs to go on, in a reply to it; return a revised plan; or, when only the customer can decide, ask one blocking question that names the part in parts. When all it waits for is the answer to its worker's own open question, do nothing: it goes on with that answer by itself."
	}
	switch {
	case s.Starting:
	case s.paused():
		prompt += "\nThe work is paused: " + s.Wait.Payload.Why + "\nReturn go_on true if the customer wants it tried again. A new plan starts it again too. Otherwise it waits, so don't say that it goes on."
	case change.held:
		prompt += "\nThe customer stopped the work. Return go_on true only if they want it to go on now. A changed plan is kept, but waits until they say so or press Resume; then don't say that it goes on."
	case s.Control != "":
		prompt += "\nThe customer stopped the work after they wrote this. It waits until they say that it goes on or press Resume, so don't say that you go on."
	}
	out := &change.out
	err = e.askLead(ctx, lead, s, hears, "Reading the project chat", prompt, out, func() error {
		switch {
		case s.Starting:
			if bare && out.Plan != nil {
				return errors.New("a contextual skill request needs a reply without a new plan")
			}
			return e.validateStartTurn(ctx, s, *out)
		case out.Image != nil:
			return validateImageReply(*out, at.heard)
		case out.GoOn && !change.held:
			return errors.New("go_on is only for work that the customer wants to go on after it was stopped or paused")
		case out.Review != nil || out.Done:
			return errors.New("answering the chat cannot review or complete a milestone")
		case bare && out.Plan != nil:
			return errors.New("a contextual skill request needs a reply without a new plan")
		case out.Plan == nil && out.Roadmap == nil:
			return e.settled(ctx, s, *out, at.heard)
		case !s.Done || out.Plan == nil:
			return s.validateRevision(*out, s.Plan.Milestone.Number)
		}
		proposed := *out.Plan
		if proposed.FollowUpPR != "" {
			if !offer[proposed.FollowUpPR] {
				return errors.New("use an offered open pull request identifier or null")
			}
			for _, part := range proposed.Parts {
				member, err := s.member(part.Folder)
				if err != nil || member.Repository.CommonDir != s.Repository.CommonDir {
					return errors.New("an open pull request follow-up must keep its work in the pull request repository")
				}
			}
			proposed.FollowUpPR = ""
		}
		return s.validateRevision(leadTurn{Plan: &proposed, Roadmap: out.Roadmap}, len(s.Roadmap)+1)
	})
	if err == nil {
		change.begin = e.saidStart(ctx, s, *out, at.heard)
	}
	return change, err
}

// applyChange makes a talk's decision the project's. When the work has moved
// on since, the messages wait again and are answered knowing it.
func (e *Engine) applyChange(ctx context.Context, s *projectState, change leadChange, source leadSource) error {
	if change.starting {
		asked := operatorMessage(source.messages)
		if change.begin != "" {
			s.mu.Lock()
			s.keepNotes(change.out)
			s.mu.Unlock()
		}
		switch {
		case !s.Starting && change.begin != "":
			return e.save(ctx, s, messageIDs(source.messages)...) // the button was as quick
		case !s.Starting && change.out.Start != nil && s.Plan.Revision == change.revision:
			// Start was pressed meanwhile. The work waits for this talk, so it
			// goes by the newer card, which has their message in it.
			return e.applyStart(ctx, s, change.out, source)
		case !s.Starting:
			return nil
		case change.begin != "":
			return e.begin(ctx, s, change.begin, asked, messageIDs(source.messages)...)
		}
		return e.applyStart(ctx, s, change.out, source)
	}
	if s.Delivery != nil && e.deliveryStarted(ctx, s) {
		// All of its folders change or none, so it finishes first.
		if err := e.execute(ctx, s); err != nil {
			return err
		}
		if s.Delivery != nil {
			return errors.Join(e.post(ctx, s, "Part of this milestone is delivered already, so your change comes after it. Please send it again once the delivery is finished."),
				e.save(ctx, s, messageIDs(source.messages)...))
		}
	}
	out := change.out
	if out.Plan != nil && (s.Plan.Revision != change.revision || s.Done != change.done) {
		return nil
	}
	if out.GoOn {
		s.goOn(operatorMessage(source.messages))
	}
	if out.Plan != nil && s.Done {
		if err := e.syncMembers(ctx, s); err != nil {
			return err
		}
	}
	return e.applyLead(ctx, s, out, source)
}

// speak posts the Lead's replies, each to the customer or to the agents it
// names, and closes the questions the messages answered. The project's rules
// change before that, so that whoever hears of it finds them changed.
func (e *Engine) speak(ctx context.Context, s *projectState, out *leadTurn, key string, heard []store.Message) error {
	if err := e.keepRules(ctx, s, out); err != nil {
		return err
	}
	for i, reply := range out.Replies {
		if strings.TrimSpace(reply.Text) == "" {
			continue
		}
		for j, to := range eachOf(reply.To) {
			post := store.ChatPost{ProjectID: s.ProjectID, From: leadID(s.ProjectID), To: to, ClientID: fmt.Sprintf("%s:%d.%d", key, i, j), Text: reply.Text, Detail: reply.Detail, On: reply.On}
			_, _, err := e.say(ctx, post)
			if errors.Is(err, store.ErrInvalid) { // the agent left meanwhile
				post.To = ""
				_, _, err = e.say(ctx, post)
			}
			if err != nil {
				return err
			}
		}
	}
	if answer := cmp.Or(operatorMessage(heard).ID, latestFrom(heard, "app").ID); answer != "" {
		for _, id := range out.Answered {
			if err := e.cfg.Store.AnswerQuestion(ctx, id, answer); err != nil {
				return err
			}
		}
	}
	out.Replies, out.Answered = nil, nil
	return nil
}

// operatorMessage is the customer's latest of these messages.
func operatorMessage(messages []store.Message) store.Message {
	return latestFrom(messages, "operator")
}

func latestFrom(messages []store.Message, kind string) store.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Author.Kind == kind {
			return messages[i]
		}
	}
	return store.Message{}
}

func messageIDs(messages []store.Message) []string {
	ids := make([]string, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
	}
	return ids
}
