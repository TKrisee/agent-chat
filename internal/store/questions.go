package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type QuestionInput struct {
	HomePermissionTicket                                               string
	ChannelID, RequesterID, ClientID, Question, Assumption, Continuing string
	Blocking                                                           bool
	Options                                                            []QuestionOption
}

type AttentionInput struct {
	ChannelID, RequesterID, ClientID, Kind, Title, Body string
	NeedsReply                                          bool
}

func (s *Store) SaveQuestion(ctx context.Context, principal string, input QuestionInput) (Message, error) {
	if strings.TrimSpace(input.Question) == "" {
		return Message{}, ErrInvalid
	}
	options := map[string]bool{}
	for _, option := range input.Options {
		if option.ID == "" || strings.TrimSpace(option.Label) == "" || options[option.ID] {
			return Message{}, ErrInvalid
		}
		options[option.ID] = true
	}
	card := &MessageCard{Type: "question", QuestionCard: &QuestionCard{
		Question: input.Question, Assumption: input.Assumption, Continuing: input.Continuing,
		Blocking: input.Blocking, Options: input.Options, HomePermissionTicket: input.HomePermissionTicket,
	}}
	return s.saveInteractionCard(ctx, principal, input.ChannelID, input.RequesterID, input.ClientID, input.Question, "Question", card)
}

func (s *Store) SaveAttention(ctx context.Context, principal string, input AttentionInput) (Message, error) {
	switch input.Kind {
	case "folder_missing", "stuck", "low_disk", "signin", "unstable", "lfs":
	default:
		return Message{}, ErrInvalid
	}
	if strings.TrimSpace(input.Title) == "" || strings.TrimSpace(input.Body) == "" {
		return Message{}, ErrInvalid
	}
	card := &MessageCard{Type: "attention", AttentionCard: &AttentionCard{
		Kind: input.Kind, Title: input.Title, Body: input.Body, NeedsReply: input.NeedsReply,
	}}
	return s.saveInteractionCard(ctx, principal, input.ChannelID, input.RequesterID, input.ClientID, input.Body, input.Title, card)
}

func (s *Store) saveInteractionCard(ctx context.Context, principal, channelID, requester, clientID, text, title string, card *MessageCard) (Message, error) {
	if principal == "" || channelID == "" || clientID == "" {
		return Message{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	if _, err := lookupChannel(ctx, tx, principal, channelID); err != nil {
		return Message{}, err
	}
	author := Author{Kind: "app", ID: "app", Name: "App"}
	existing, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+
		"WHERE m.author_id=? AND m.channel_id=? AND m.client_id=?", author.ID, channelID, clientID), principal)
	if err == nil {
		return existing, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return Message{}, err
	}
	message, err := insertMessage(ctx, tx, principal, Message{ChannelID: channelID, ClientID: clientID,
		RequesterID: requester, Author: author, Kind: card.Type, Text: text, Card: card}, principal)
	if err != nil {
		return Message{}, err
	}
	if err := insertInbox(ctx, tx, principal, message, card.Type, title); err != nil {
		return Message{}, err
	}
	return message, s.commitEvents(tx)
}

func validateQuestionAnswer(ctx context.Context, tx *sql.Tx, channelID string, input SendInput) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT card FROM messages WHERE id=? AND channel_id=? AND kind='question'",
		input.Action.SourceMessageID, channelID).Scan(&raw)
	if err != nil {
		return recordError(err)
	}
	var card MessageCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return err
	}
	if card.QuestionCard == nil || card.AnswerMessageID != "" {
		return ErrInvalid
	}
	if input.Action.OptionID == "" {
		if card.HomePermissionTicket != "" {
			return ErrInvalid
		}
		if strings.TrimSpace(input.Text) != "" {
			return nil
		}
		return ErrInvalid
	}
	for _, option := range card.Options {
		if input.Action.OptionID == option.ID {
			return nil
		}
	}
	return ErrInvalid
}

func (s *Store) QueueAnswer(ctx context.Context, principal, questionID, clientID, text, optionID string) (Message, error) {
	var channelID string
	var raw []byte
	if err := s.db.QueryRowContext(ctx, "SELECT channel_id,card FROM messages WHERE id=? AND kind='question'", questionID).Scan(&channelID, &raw); err != nil {
		return Message{}, recordError(err)
	}
	if optionID != "" && strings.TrimSpace(text) == "" {
		var card MessageCard
		if err := json.Unmarshal(raw, &card); err != nil {
			return Message{}, err
		}
		if card.QuestionCard != nil {
			for _, option := range card.Options {
				if option.ID == optionID {
					text = option.Label
					break
				}
			}
		}
	}
	return s.Send(ctx, principal, SendInput{ChannelID: channelID, ClientID: clientID, Text: text, ReplyTo: questionID,
		Action: &ProjectAction{Kind: "answer", SourceMessageID: questionID, OptionID: optionID}})
}

func (s *Store) QueueControl(ctx context.Context, principal, projectID, clientID, action string) (Message, error) {
	_, channel, err := lookupProjectChannel(ctx, s.db, principal, projectID)
	if err != nil {
		return Message{}, err
	}
	switch action {
	case "stop", "pause", "resume":
	default:
		return Message{}, ErrInvalid
	}
	return s.Send(ctx, principal, SendInput{ChannelID: channel.ID, ClientID: clientID,
		Text: "/" + action, Action: &ProjectAction{Kind: action}})
}

func (s *Store) ResolveQuestion(ctx context.Context, principal, questionID, answerMessageID string) (Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	query := "SELECT " + messageColumns + messageJoin + "WHERE m.id=?"
	question, err := scanMessage(tx.QueryRowContext(ctx, query, questionID), principal)
	if err != nil {
		return Message{}, err
	}
	if _, err := lookupChannel(ctx, tx, principal, question.ChannelID); err != nil {
		return Message{}, err
	}
	answer, err := scanMessage(tx.QueryRowContext(ctx, query, answerMessageID), principal)
	if err != nil {
		return Message{}, err
	}
	if question.Card == nil || question.Card.QuestionCard == nil || answer.ChannelID != question.ChannelID ||
		answer.Author.ID != principal || answer.Action == nil || answer.Action.Kind != "answer" || answer.Action.SourceMessageID != questionID {
		return Message{}, ErrInvalid
	}
	card := question.Card.QuestionCard
	if card.AnswerMessageID != "" {
		if card.AnswerMessageID == answerMessageID {
			return question, tx.Commit()
		}
		return Message{}, ErrInvalid
	}
	stale := false
	if card.HomePermissionTicket != "" {
		err := resolveHomePermission(ctx, tx, principal, question.ChannelID, card.HomePermissionTicket, answer.Action.OptionID)
		if errors.Is(err, ErrNotFound) {
			stale = true
		} else if err != nil {
			return Message{}, err
		}
	}
	card.AnswerMessageID, card.Answered = answer.ID, answer.Text
	if answer.Action.OptionID != "" {
		for _, option := range card.Options {
			if option.ID == answer.Action.OptionID {
				card.Answered = option.Label
				break
			}
		}
	}
	if stale {
		card.Answered = "Expired. Home access was not changed."
	}
	payload, err := json.Marshal(question.Card)
	if err != nil {
		return Message{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET card=? WHERE id=?", payload, question.ID); err != nil {
		return Message{}, err
	}
	if err := addEvent(ctx, tx, question.ChannelID, principal, "message.updated", question); err != nil {
		return Message{}, err
	}
	if _, err := changeInbox(ctx, tx, principal, question.ID, true); err != nil {
		return Message{}, err
	}
	return question, s.commitEvents(tx)
}

func (s *Store) OpenQuestions(ctx context.Context, principal, channelID string) ([]Message, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := lookupChannel(ctx, tx, principal, channelID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+messageColumns+messageJoin+`
JOIN inbox_items i ON i.message_id=m.id
WHERE m.channel_id=? AND i.principal=? AND m.kind='question' AND NOT i.resolved
ORDER BY m.seq`, channelID, principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		message, err := scanMessage(rows, principal)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return messages, tx.Commit()
}
