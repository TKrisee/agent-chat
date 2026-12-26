package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

// The project chat carries every message. An agent writes with post_message
// or in its result, and the operator reads all of it. A message that names a
// member is handed to that member alone, as inbox.go describes.

func leadID(projectID string) string { return "lead:" + projectID }

func workerID(partID string) string { return "worker:" + partID }

// say posts a member's message, to everyone or to the member it names.
func (e *Engine) say(ctx context.Context, post store.ChatPost) (store.Message, *store.Member, error) {
	post.Text, post.Detail = hideSecrets(post.Text), hideSecrets(post.Detail)
	message, target, err := e.cfg.Store.Post(ctx, post)
	e.alive(post.From)
	if err == nil && target != nil {
		e.signal()
	}
	return message, target, err
}

// tell posts an agent's message and says when the member it names gets it.
func (e *Engine) tell(ctx context.Context, post store.ChatPost) (string, error) {
	_, target, err := e.say(ctx, post)
	if err != nil || target == nil {
		return "Posted.", err
	}
	switch {
	case target.Kind == "reviewer":
		return "Posted. The Reviewer reads it when it looks again.", nil
	case target.State == "waiting":
		return "Posted. " + target.Name + " hasn't started and gets it with its assignment.", nil
	case target.State == "offline":
		if post.From == leadID(post.ProjectID) {
			return "Posted, but " + target.Name + " has finished and won't act on it. Plan the work if it is still needed.", nil
		}
		return "Posted. " + target.Name + " has finished its part, so the Lead answers you.", nil
	}
	return "Posted. " + target.Name + " gets it right away. Go on with your work; an answer reaches you in this turn.", nil
}

const postTool = "post_message"

// eachOf is who a message goes to: the members it names, one after the other,
// or everyone. The chat shows the copies as one message.
func eachOf(to []string) []string {
	if len(to) == 0 {
		return []string{""}
	}
	return to
}

// text is a text argument of an app tool.
func text(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

// chatTools let a member write in the project chat and look something up in it.
func (e *Engine) chatTools(projectID, member string) []mcpproxy.Internal {
	var shown sync.Map // the other agents' answers the member has been told of
	return []mcpproxy.Internal{{
		Name: postTool, Description: "Write a message in the project chat, which the customer reads.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"text"},
			"properties": map[string]any{
				"text": text("The message, in plain words the customer understands."),
				"to": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "The names of the other members it is for, such as Lead or Worker 2. Leave it out to write to the customer."},
				"detail": text("Only for another agent: exact names, formats or errors it needs. The customer sees it folded away."),
				"files":  filesArgument,
				"ask": map[string]any{"type": "array", "maxItems": 4, "items": map[string]any{"type": "string"},
					"description": "Only when you need the customer's word on this, such as their OK on a picture: the short answers they can press, such as \"Looks good\". Each says all you need to go on; \"Change something\" doesn't, and they can answer in words anyway. The question stays in their Inbox until they do, and you get the answer."},
				"on": map[string]any{"type": "integer", "description": "The number of the customer's message you answer; the chat then shows your answer with it. With one emoji as text, any message's number: the emoji shows on that message."},
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Text, Detail   string
				To, Files, Ask []string
				On             int64
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("give the message in text, to as a list of names and files and ask as lists")
			}
			if len(in.Ask) != 0 && len(in.To) != 0 {
				return "", errors.New("ask is for the customer: leave out to, or ask")
			}
			files, err := workplaceOf(ctx).read(in.Files)
			if err != nil {
				return "", err
			}
			if in.On != 0 && len(in.To)+len(in.Ask)+len(files) == 0 && !store.IsEmoji(in.Text) {
				other, err := e.cfg.Store.OthersAnswer(ctx, projectID, in.On, member)
				if err != nil {
					return "", err
				}
				if _, seen := shown.LoadOrStore(other.ID, true); other.ID != "" && !seen {
					return "", fmt.Errorf("not posted: %s has already answered this, and the customer has read it: “%s” Post only what that leaves out, such as when it will be ready, or nothing", other.Author.Name, other.Text)
				}
			}
			var said []string
			for _, to := range eachOf(in.To) {
				told, err := e.tell(ctx, store.ChatPost{ProjectID: projectID, From: member, To: to, Text: in.Text, Detail: in.Detail, Files: files, On: in.On, Ask: in.Ask})
				if err != nil && len(in.To) < 2 {
					return "", err
				} else if err != nil {
					told = to + " didn't get it: " + err.Error()
				}
				said = append(said, told)
			}
			return strings.Join(said, "\n"), nil
		},
	}, {
		Name: "read_chat", Description: "Look something up in the project chat: who takes part, and the latest messages.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"find":   text("Only messages that contain this text."),
				"files":  map[string]any{"type": "boolean", "description": "Only the messages that came with pictures, videos or other files, and everything the customer wrote. The latest 100."},
				"before": map[string]any{"type": "integer", "description": "With files: only messages before this number, to read further back."},
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Find   string
				Files  bool
				Before int64
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("give the text to look for in find, or files as true and before as a number")
			}
			if in.Files {
				messages, err := e.cfg.Store.FileLog(ctx, projectID, in.Before, 100)
				return e.chatLines(ctx, projectID, messages, nil), err
			}
			members, err := e.chatMembers(ctx, projectID, member)
			if err != nil {
				return "", err
			}
			log, err := e.chatLog(ctx, projectID, "", in.Find, nil)
			return members + "\n\n" + log, err
		},
	}}
}

// chatGuidance is how a member with the chat tools writes, by the operator's
// choice of how much agents talk.
func (e *Engine) chatGuidance(ctx context.Context) string {
	guidance := "\n\n" + e.prompts["chat"]
	if e.chatter(ctx) == "brief" {
		guidance += "\nThe customer chose short updates: write to them only when something goes wrong, when the plan changes and when you answer them. Still write to another agent when your work needs it."
	}
	return guidance
}

func (e *Engine) chatter(ctx context.Context) string {
	settings, _ := e.cfg.Store.Settings(ctx)
	return settings.Chatter
}

// chatMembers lists who takes part besides the reader.
func (e *Engine) chatMembers(ctx context.Context, projectID, reader string) (string, error) {
	members, err := e.cfg.Store.ChatMembers(ctx, projectID)
	if err != nil {
		return "", err
	}
	own, others := "", []string{"the customer"}
	for _, member := range members {
		line := member.Name
		if member.ID == reader {
			own = "You are " + line + ". "
			continue
		}
		if member.Kind != "lead" {
			state := map[string]string{"waiting": "not running", "offline": "finished"}[member.State]
			line += " (" + strings.Trim(member.Doing+", "+strings.TrimSpace(state), ", ") + ")"
		}
		others = append(others, line)
	}
	return own + "Also in the project chat: " + strings.Join(others, ", ") + ".", nil
}

// chatLog is the latest of the project chat, one message a line, without the
// messages skip leaves out. With a member it is what was written to or by it.
func (e *Engine) chatLog(ctx context.Context, projectID, member, find string, skip func(store.Message) bool) (string, error) {
	messages, err := e.cfg.Store.ChatLog(ctx, projectID, member, find, 40)
	return e.chatLines(ctx, projectID, messages, skip), err
}

func (e *Engine) chatLines(ctx context.Context, projectID string, messages []store.Message, skip func(store.Message) bool) string {
	var lines []string
	for _, message := range messages {
		if skip == nil || !skip(message) {
			lines = append(lines, e.chatLine(ctx, projectID, message, message.Text))
		}
	}
	return strings.Join(lines, "\n")
}

// pressed says what a press on Stop, Pause or Resume means for the agents.
var pressed = map[string]string{
	"stop":   "pressed Stop: all work ended there and waits.",
	"pause":  "pressed Pause: whoever is at work finishes it first, and nothing new starts.",
	"resume": "pressed Resume: the stop or pause before this is over, and the work goes on.",
}

// chatLine shows a message to an agent as "#12 2 Jan 15:04 Worker 1 → Worker 2: text".
// A press has no number: the customer wrote nothing, so nobody answers it.
func (e *Engine) chatLine(ctx context.Context, projectID string, message store.Message, text string) string {
	if message.Action != nil && pressed[message.Action.Kind] != "" {
		return message.At.Local().Format(clock) + " The customer " + pressed[message.Action.Kind]
	}
	from := message.Author.Name
	switch {
	case message.Author.Kind == "operator":
		from = "Customer"
	case message.Kind == "question" && message.Author.Kind == "app":
		from = "Question to the customer"
	case message.Kind == "question":
		from += " asks the customer"
	case message.Kind == "delivery":
		from = "Delivered"
	}
	if message.TargetMemberID != "" {
		to := "someone who left"
		if member, err := e.cfg.Store.Member(ctx, projectID, message.TargetMemberID); err == nil {
			to = member.Name
			if member.State == "offline" && member.Kind != "reviewer" {
				to += " (finished)"
			}
		}
		from += " → " + to
	}
	if about := message.ReplyTo; about != nil {
		whose := about.AuthorName
		if about.AuthorKind == "operator" {
			whose = "Customer"
		}
		from += fmt.Sprintf(" (about #%d from %s “%s”)", about.Seq, whose, about.Excerpt)
	}
	e.keepFiles(ctx, projectID, message.Attachments)
	text += e.attachedTo(projectID, message.Attachments)
	if len(message.Collection) != 0 {
		text += fmt.Sprintf(" [with %d files as one download]", len(message.Collection))
	}
	if message.Detail != "" {
		text += " [detail: " + message.Detail + "]"
	}
	for _, reaction := range message.Reactions {
		text += " [" + reaction.Emoji + " from " + cmp.Or(reaction.By, "the customer") + "]"
	}
	return fmt.Sprintf("#%d %s %s: %s", message.Seq, message.At.Local().Format(clock), from, text)
}

var (
	secretValue = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)|\b(?:(?:gh[pousr]_|github_pat_|sk-|glpat-|xox[baprs]-)[A-Za-z0-9_-]{16,}|(?:AKIA|ASIA)[A-Z0-9]{16}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)
	secretGiven = regexp.MustCompile(`(?i)((?:(?:api|access|private|secret|encryption)[ _-]?key|token|secret|password|passphrase|passcode|(?:access|verification|one-time|login|recovery) code)["']?\s*(?:[:=]|\bis\b|\bwas\b)\s*|\bBearer\s+)(\S*[0-9]\S*)`)
	secretInURL = regexp.MustCompile(`(://[^/\s:@]*:)[^/\s@]+@`)
)

// hideSecrets replaces each password or key in a chat message. The rest of
// the message stays as written.
func hideSecrets(text string) string {
	text = secretValue.ReplaceAllString(text, "[hidden]")
	text = secretInURL.ReplaceAllString(text, "${1}[hidden]@")
	return secretGiven.ReplaceAllStringFunc(text, func(match string) string {
		parts := secretGiven.FindStringSubmatch(match)
		value := strings.TrimRight(parts[2], `.,;:!?)"'`)
		if len(value) < 6 {
			return match
		}
		return parts[1] + "[hidden]" + strings.TrimPrefix(parts[2], value)
	})
}

// leadChat is what every Lead turn sees of the chat: who takes part, its open
// questions, where the finished work is, and the latest messages, also the
// ones between the customer and a worker. The messages the turn is about are in its own prompt, and a
// command that is answered beside the work, such as /learn, has its own turn.
func (e *Engine) leadChat(ctx context.Context, s *projectState, at *seat) (string, error) {
	members, err := e.chatMembers(ctx, s.ProjectID, leadID(s.ProjectID))
	if err != nil {
		return "", err
	}
	log, err := e.chatLog(ctx, s.ProjectID, "", "", func(message store.Message) bool {
		return at != nil && (isNonWorkInput(message) || slices.ContainsFunc(at.heard, func(heard store.Message) bool { return heard.ID == message.ID }))
	})
	if err != nil {
		return "", err
	}
	cards, err := e.cfg.Store.OpenQuestions(ctx, s.ChannelID)
	if err != nil {
		return "", err
	}
	rules, err := e.rulesText(ctx, s.ProjectID, true)
	if err != nil {
		return "", err
	}
	text := "\n\n" + members + rules
	for _, card := range cards {
		kind := "A card that only its buttons answer, not the chat"
		switch {
		case card.Card.Start != nil:
			kind = "The start card that waits for the customer (ID " + card.ID + ")"
		case card.Card.AgentQuestion():
			kind = "Open question to the customer (ID " + card.ID + ")"
			if card.Author.Kind == "worker" {
				kind = "Open question of " + card.Author.Name + " to the customer (ID " + card.ID + "). When they answer it here in the chat, put this ID in answered and tell " + card.Author.Name
			}
		}
		text += "\n" + kind + ": " + card.Card.QuestionCard.Question
		for _, step := range card.Card.Setup {
			text += "\n- " + step.Text
			if step.Done {
				text += " (done)"
			}
		}
	}
	text += e.whereWorkIs(ctx, s)
	if log != "" {
		text += "\nThe project chat before this:\n" + log
	}
	return text + "\n", nil
}

// openQuestions are the cards the customer can answer in their own words: the
// agents' questions, and the start card.
func (e *Engine) openQuestions(ctx context.Context, s *projectState) ([]store.Message, error) {
	cards, err := e.cfg.Store.OpenQuestions(ctx, s.ChannelID)
	return slices.DeleteFunc(cards, func(message store.Message) bool { return !message.Card.AgentQuestion() && message.Card.Start == nil }), err
}

// validateReplies checks that replies go to agents who are here and that the
// answered questions are open.
func (e *Engine) validateReplies(ctx context.Context, s *projectState, out *leadTurn) error {
	members, err := e.cfg.Store.ChatMembers(ctx, s.ProjectID)
	if err != nil {
		return err
	}
	var workers []string
	for _, member := range members {
		if member.Kind == "worker" && member.State != "offline" {
			workers = append(workers, member.Name)
		}
	}
	for _, reply := range out.Replies {
		for _, to := range reply.To {
			if !(reply.On != 0 && store.IsEmoji(reply.Text)) && !slices.ContainsFunc(workers, func(name string) bool { return strings.EqualFold(name, to) }) {
				return fmt.Errorf("replies.to %q: use an empty list for the customer, or names of: %s", to, strings.Join(workers, ", "))
			}
		}
	}
	questions, err := e.openQuestions(ctx, s)
	if err != nil {
		return err
	}
	for _, id := range out.Answered {
		if !slices.ContainsFunc(questions, func(question store.Message) bool { return question.ID == id }) {
			return fmt.Errorf("answered: %q is not the ID of an open question", id)
		}
	}
	return nil
}

// workerChat is what a worker starts with from the chat: who takes part, and
// what was written to or by it, also while it wasn't running.
func (e *Engine) workerChat(ctx context.Context, projectID, member string) (string, error) {
	members, err := e.chatMembers(ctx, projectID, member)
	if err != nil {
		return "", err
	}
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return "", err
	}
	log, err := e.chatLog(ctx, projectID, member, "", nil)
	if err != nil || log == "" {
		return members, err
	}
	text, waiting := members+"\nYou start now, so any stop or pause before this is over, whoever wrote that it holds.\nWritten to and by you before now:\n"+log, false
	for _, message := range pending {
		if message.TargetMemberID != member || isNonWorkInput(message) {
			continue
		}
		waiting = true
		if message.Skill != "" {
			_, asked, err := e.invocation(ctx, message)
			if err != nil {
				return "", e.rejectSkillCommand(ctx, message, err)
			}
			text += "\n" + asked
		}
		if err := e.cfg.Store.MarkProjectInput(ctx, message.ID); err != nil {
			return "", err
		}
	}
	if waiting {
		text += "\nThe last of these waited for you. Take them into account, and answer the ones that need it with " + postTool + "."
	}
	return text, nil
}

// sayReport posts what a worker's report says to the customer, or to the
// member it answers.
func (e *Engine) sayReport(ctx context.Context, s *projectState, member, to string, report workerReport) {
	if report.Message == nil || strings.TrimSpace(*report.Message) == "" {
		return
	}
	if _, _, err := e.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: member, To: to, ClientID: "report:" + report.runID, Text: *report.Message}); err != nil {
		slog.Warn("Could not post a worker's report in the project chat", "error", err)
	}
}
