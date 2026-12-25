package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// folderOption answers a card with the folder the operator chose, whose path
// is the text.
const folderOption = "folder"

// ErrButtonAnswerRequired describes typed text sent to an open button-only card.
var ErrButtonAnswerRequired = fmt.Errorf("question requires a button answer: %w", ErrInvalid)

type QuestionInput struct {
	Permission                                            *PermissionRequest
	Start                                                 *StartCard
	ChannelID, ClientID, Question, Assumption, Continuing string
	ReplyTo                                               string // the message the question is about
	Blocking, FolderPicker                                bool
	Replaces                                              bool // takes the place of the chat's open cards
	WaitingParts                                          []string
	Setup                                                 []SetupStep
	Options                                               []QuestionOption
	Changes                                               []ChangedFile
	CommitMessage                                         string
}

func (s *Store) SaveQuestion(ctx context.Context, input QuestionInput) (Message, error) {
	if strings.TrimSpace(input.Question) == "" {
		return Message{}, ErrInvalid
	}
	card := &MessageCard{Type: "question", QuestionCard: &QuestionCard{
		Permission: input.Permission, Start: input.Start, WaitingParts: input.WaitingParts,
		Question: input.Question, Setup: input.Setup, Assumption: input.Assumption, Continuing: input.Continuing,
		Blocking: input.Blocking, FolderPicker: input.FolderPicker, Options: input.Options,
		Changes: input.Changes, CommitMessage: input.CommitMessage,
	}}
	title := "Question"
	if input.Start != nil {
		title = "Ready to start"
	}
	return s.saveInteractionCard(ctx, title, Message{ChannelID: input.ChannelID, ClientID: input.ClientID, Text: input.Question, Card: card}, input.ReplyTo, input.Replaces)
}

// replacedCard is what an open card shows once a newer one takes its place.
const replacedCard = "Replaced by the newer version below."

func (s *Store) saveInteractionCard(ctx context.Context, title string, message Message, about string, replaces bool) (Message, error) {
	channelID, card := message.ChannelID, message.Card
	if channelID == "" || message.ClientID == "" {
		return Message{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		if _, err := lookupChannel(ctx, tx, channelID); err != nil {
			return Message{}, err
		}
		if existing, err := messageByClient(ctx, tx, channelID, appAuthor.ID, message.ClientID); !errors.Is(err, ErrNotFound) {
			return existing, err
		}
		if card.QuestionCard != nil && card.Permission != nil {
			project, err := permissionTarget(ctx, tx, channelID, *card.Permission)
			if err != nil {
				return Message{}, err
			}
			if card.Permission.enabled(project) {
				return Message{}, ErrNotFound
			}
		}
		if about != "" {
			source, err := queryMessage(ctx, tx, "WHERE m.id=? AND m.channel_id=?", about, channelID)
			if err != nil {
				return Message{}, err
			}
			message.ReplyTo = replyTo(source)
		}
		if replaces {
			open, err := openQuestions(ctx, tx, channelID)
			if err != nil {
				return Message{}, err
			}
			for _, prior := range open {
				if prior.Author.Kind != "app" {
					continue // what an agent asked about its own work stands
				}
				prior.Card.Answered = replacedCard
				if err := saveResolvedQuestion(ctx, tx, prior); err != nil {
					return Message{}, err
				}
			}
		}
		message.Author, message.Kind, message.MentionsMe = appAuthor, card.Type, true
		message, err := insertMessage(ctx, tx, message)
		if err != nil {
			return Message{}, err
		}
		return message, insertInbox(ctx, tx, message, card.Type, title)
	})
}

func validateQuestionAnswer(ctx context.Context, tx *sql.Tx, channelID string, input SendInput) error {
	card, err := readRecord[MessageCard](tx.QueryRowContext(ctx,
		"SELECT card FROM messages WHERE id=? AND channel_id=? AND kind='question'", input.Action.SourceMessageID, channelID))
	if err != nil {
		return err
	}
	if card.AnswerMessageID != "" || card.Answered != "" {
		return ErrInvalid
	}
	if input.Action.OptionID == "" {
		if strings.TrimSpace(input.Text) == "" {
			return ErrInvalid
		}
		if card.Permission != nil {
			return ErrButtonAnswerRequired
		}
		return nil
	}
	folder := input.Action.OptionID == folderOption && (card.FolderPicker || card.Start != nil) && input.Text != ""
	if !folder && option(card.QuestionCard, input.Action.OptionID) == nil {
		return ErrInvalid
	}
	return nil
}

func option(card *QuestionCard, id string) *QuestionOption {
	for i := range card.Options {
		if card.Options[i].ID == id {
			return &card.Options[i]
		}
	}
	return nil
}

func (s *Store) QueueAnswer(ctx context.Context, questionID, clientID, text, optionID string) (Message, error) {
	var channelID string
	var raw []byte
	if err := s.db.QueryRowContext(ctx, "SELECT channel_id,card FROM messages WHERE id=? AND kind='question'", questionID).Scan(&channelID, &raw); err != nil {
		return Message{}, recordError(err)
	}
	var card MessageCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return Message{}, err
	}
	if chosen := option(card.QuestionCard, optionID); chosen != nil {
		text = chosen.Label
	}
	return s.Send(ctx, SendInput{ChannelID: channelID, ClientID: clientID, Text: text, ReplyTo: questionID,
		Action: &ProjectAction{Kind: "answer", SourceMessageID: questionID, OptionID: optionID}})
}

func (s *Store) QueueControl(ctx context.Context, projectID, clientID, action string) (Message, error) {
	_, channel, err := lookupProjectChannel(ctx, s.db, projectID)
	if err != nil {
		return Message{}, err
	}
	switch action {
	case "stop", "pause", "resume":
	default:
		return Message{}, ErrInvalid
	}
	return s.Send(ctx, SendInput{ChannelID: channel.ID, ClientID: clientID,
		Text: "/" + action, Action: &ProjectAction{Kind: action}})
}

func (s *Store) ResolveQuestion(ctx context.Context, questionID, answerMessageID string) (Message, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		question, err := queryMessage(ctx, tx, "WHERE m.id=?", questionID)
		if err != nil {
			return Message{}, err
		}
		if _, err := lookupChannel(ctx, tx, question.ChannelID); err != nil {
			return Message{}, err
		}
		answer, err := queryMessage(ctx, tx, "WHERE m.id=?", answerMessageID)
		if err != nil {
			return Message{}, err
		}
		return resolveQuestion(ctx, tx, question, answer)
	})
}

func resolveQuestion(ctx context.Context, tx *sql.Tx, question, answer Message) (Message, error) {
	if question.Card == nil || question.Card.QuestionCard == nil || answer.ChannelID != question.ChannelID || answer.Author.ID != OperatorID {
		return Message{}, ErrInvalid
	}
	card := question.Card.QuestionCard
	// A plain chat message can answer a question too, but no permission.
	action := ProjectAction{Kind: "answer", SourceMessageID: question.ID}
	if !answer.ForAgent() {
		action = *answer.Action
	}
	if action.Kind != "answer" || action.SourceMessageID != question.ID || answer.ForAgent() && card.Permission != nil {
		return Message{}, ErrInvalid
	}
	if card.AnswerMessageID != "" || card.Answered != "" {
		if card.AnswerMessageID == answer.ID {
			return question, nil
		}
		return Message{}, ErrInvalid
	}
	stale := ""
	if card.Permission != nil {
		err := resolvePermission(ctx, tx, question.ChannelID, *card.Permission, action.OptionID)
		if errors.Is(err, ErrNotFound) {
			stale = "Too late. Nothing was changed."
			if card.Permission.Kind == "skillImport" {
				stale = "Too late. The skill was not added."
			}
		} else if err != nil {
			return Message{}, err
		} else {
			card.PermissionGranted = action.OptionID == allowPermission
		}
	}
	card.AnswerMessageID, card.Answered = answer.ID, answer.Text
	if chosen := option(card, action.OptionID); chosen != nil {
		card.Answered = chosen.Label
	}
	question.Pinned = question.Pinned || card.Start != nil // what the customer agreed to stays at hand
	if stale != "" {
		card.Answered = stale
	}
	if err := saveResolvedQuestion(ctx, tx, question); err != nil {
		return Message{}, err
	}
	return question, nil
}

// AgentQuestion reports a question of the Lead or a worker: the operator
// answers it in their own words too, and the one who asked reads the answer
// like any message.
func (c *MessageCard) AgentQuestion() bool {
	return c != nil && c.QuestionCard != nil && c.Permission == nil && c.Start == nil && !c.FolderPicker && len(c.Changes) == 0
}

// AnswerQuestion closes a question of an agent with the message that answered
// it: the operator's, or the app's news that what it asked for can be used.
func (s *Store) AnswerQuestion(ctx context.Context, questionID, messageID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		question, err := queryMessage(ctx, tx, "WHERE m.id=?", questionID)
		if err != nil {
			return err
		}
		answer, err := queryMessage(ctx, tx, "WHERE m.id=? AND m.channel_id=? AND m.author_id IN (?,?)", messageID, question.ChannelID, OperatorID, appAuthor.ID)
		if err != nil || !question.Card.AgentQuestion() || question.Card.Answered != "" {
			return err
		}
		return answerAgentQuestion(ctx, tx, question, answer)
	})
}

// WaitForAnswer makes a part wait for what its worker still asks the operator,
// and reports whether there is such a question.
func (s *Store) WaitForAnswer(ctx context.Context, channelID, worker, part string) (waits bool, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		open, err := openQuestions(ctx, tx, channelID)
		for _, question := range open {
			if question.Author.ID != worker {
				continue
			}
			waits = true
			question.Card.Blocking, question.Card.WaitingParts = true, []string{part}
			question.Card.Continuing = "Only the work that depends on this waits."
			err = errors.Join(err, saveQuestionCard(ctx, tx, question))
		}
		return err
	})
	return waits, err
}

// CloseQuestion closes an open card without an answer; note says why.
func (s *Store) CloseQuestion(ctx context.Context, questionID, note string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		question, err := queryMessage(ctx, tx, "WHERE m.id=? AND m.kind='question'", questionID)
		if err != nil || question.Card.Answered != "" {
			return err
		}
		question.Card.Answered = note
		return saveResolvedQuestion(ctx, tx, question)
	})
}

func answerAgentQuestion(ctx context.Context, tx *sql.Tx, question, answer Message) error {
	question.Card.AnswerMessageID, question.Card.Answered = answer.ID, cmp.Or(answer.Text, "See your message")
	return saveResolvedQuestion(ctx, tx, question)
}

func saveResolvedQuestion(ctx context.Context, tx *sql.Tx, question Message) error {
	if err := saveQuestionCard(ctx, tx, question); err != nil {
		return err
	}
	_, err := changeInbox(ctx, tx, question.ID, true)
	return err
}

func saveQuestionCard(ctx context.Context, tx *sql.Tx, question Message) error {
	payload, err := json.Marshal(question.Card)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET card=?,pinned=? WHERE id=?", payload, question.Pinned, question.ID); err != nil {
		return err
	}
	return addEvent(ctx, tx, question.ChannelID, "message.updated", question)
}

func (s *Store) OpenQuestions(ctx context.Context, channelID string) ([]Message, error) {
	return readValue(ctx, s, func(tx *sql.Tx) ([]Message, error) {
		if _, err := lookupChannel(ctx, tx, channelID); err != nil {
			return nil, err
		}
		return openQuestions(ctx, tx, channelID)
	})
}

func openQuestions(ctx context.Context, tx *sql.Tx, channelID string) ([]Message, error) {
	return queryMessages(ctx, tx, `
JOIN inbox_items i ON i.message_id=m.id
WHERE m.channel_id=? AND m.kind='question' AND NOT i.resolved
ORDER BY m.seq`, channelID)
}
