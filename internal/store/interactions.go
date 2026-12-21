package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type messageInteraction struct {
	Skill, SkillID, SkillVersion string
	ThreadOf                     string
	TargetMemberID               string
	Action                       *ProjectAction
	Routing                      *MessageRouting
	Steered                      *MessageSteering
}

func validateRouting(ctx context.Context, tx *sql.Tx, channel Channel, input SendInput) error {
	if input.ThreadOf == "" && input.TargetMemberID == "" && input.Action == nil {
		return nil
	}
	if (channel.Kind != "project" && !(channel.Kind == "shop" && input.Action != nil && input.Action.Kind == "answer")) || (input.ThreadOf != "" && input.TargetMemberID != "") {
		return ErrInvalid
	}
	if input.ThreadOf != "" {
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM project_parts WHERE id=? AND project_id=?", input.ThreadOf, channel.ProjectID).Scan(&id); err != nil {
			return recordError(err)
		}
	}
	if input.TargetMemberID != "" {
		member, err := projectMember(ctx, tx, channel.ProjectID, input.TargetMemberID)
		if err != nil {
			return err
		}
		if member.Kind == "worker" && member.State == "offline" {
			return ErrInvalid
		}
	}
	if input.Action == nil {
		return nil
	}
	if input.ThreadOf != "" || input.TargetMemberID != "" {
		return ErrInvalid
	}
	switch input.Action.Kind {
	case "answer":
		return validateQuestionAnswer(ctx, tx, channel.ID, input)
	case "pause", "resume", "stop":
		if input.Action.SourceMessageID == "" && input.Action.OptionID == "" {
			return nil
		}
	}
	return ErrInvalid
}

func projectMember(ctx context.Context, q querier, projectID, memberID string) (Member, error) {
	return readRecord[Member](q.QueryRowContext(ctx,
		"SELECT data FROM project_members WHERE id=? AND project_id=?", memberID, projectID))
}

func (s *Store) WorkerMentionActive(ctx context.Context, principal, projectID, memberID string) (bool, error) {
	if _, _, err := lookupProjectChannel(ctx, s.db, principal, projectID); err != nil {
		return false, err
	}
	member, err := projectMember(ctx, s.db, projectID, memberID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && member.Kind == "worker" && member.State != "offline", err
}

type TargetedMessageInput struct {
	ProjectID, SourceMessageID, Text string
	Author                           Author
}

func (s *Store) SendTargetedMessage(ctx context.Context, principal string, input TargetedMessageInput) error {
	if strings.TrimSpace(input.Text) == "" || input.Author.ID == "" ||
		(input.Author.Kind != "worker" && input.Author.Kind != "lead") {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, channel, err := lookupProjectChannel(ctx, tx, principal, input.ProjectID)
	if err != nil {
		return err
	}
	source, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.channel_id=? AND m.id=?", channel.ID, input.SourceMessageID), principal)
	if err != nil {
		return err
	}
	if source.Author.ID != principal || source.TargetMemberID == "" {
		return ErrInvalid
	}
	clientID := "targeted-reply:" + source.ID
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE channel_id=? AND author_id=? AND client_id=?)", channel.ID, input.Author.ID, clientID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return tx.Commit()
	}
	_, err = insertMessage(ctx, tx, principal, Message{
		ChannelID: channel.ID, ClientID: clientID, Author: input.Author, Text: input.Text, Kind: "text",
		TargetMemberID: source.TargetMemberID, RequesterID: principal,
		ReplyTo: &ReplyRef{MessageID: source.ID, AuthorName: source.Author.Name, AuthorInitials: initials(source.Author.Name), AuthorKind: source.Author.Kind, Excerpt: shortExcerpt(source.Text), HasAttachment: len(source.Attachments) > 0},
	}, "")
	if err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func (s *Store) SaveLeadReply(ctx context.Context, principal, projectID, clientID, text string) error {
	if clientID == "" || strings.TrimSpace(text) == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}
	author := Author{ID: "lead:" + projectID, Kind: "lead", Name: "Lead"}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE channel_id=? AND author_id=? AND client_id=?)", channel.ID, author.ID, clientID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return tx.Commit()
	}
	_, err = s.persistMessage(ctx, tx, principal, Message{ChannelID: channel.ID, ClientID: clientID, Author: author, Text: text, Kind: "text", RequesterID: principal}, "")
	return err
}

func (s *Store) SetMessageRouting(ctx context.Context, principal, id string, routing MessageRouting, steered *MessageSteering) (Message, error) {
	switch routing.State {
	case "pending", "received", "handed_off":
	default:
		return Message{}, ErrInvalid
	}
	return s.mutateMessage(ctx, principal, id, func(tx *sql.Tx, message Message) error {
		if message.Author.ID != principal || message.Author.Kind != "operator" || message.Deleted || message.Action != nil || (message.Skill == "" && exactControlText(message.Text)) {
			return ErrInvalid
		}
		if steered == nil {
			steered = message.Steered
		}
		data, err := json.Marshal(messageInteraction{Skill: message.Skill, SkillID: message.SkillID, SkillVersion: message.SkillVersion, ThreadOf: message.ThreadOf, TargetMemberID: message.TargetMemberID, Action: message.Action, Routing: &routing, Steered: steered})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE messages SET interaction=? WHERE id=?", data, id)
		return err
	})
}
