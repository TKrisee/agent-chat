package store

import (
	"context"
	"strings"
)

// SendChatter publishes a member's short note in the main project transcript.
// A supplied part links to its thread without moving the note into the thread.
func (s *Store) SendChatter(ctx context.Context, principal string, input PartMessageInput) error {
	if principal == "" || input.ProjectID == "" || input.ClientID == "" || strings.TrimSpace(input.Text) == "" ||
		input.Author.ID == "" || input.Author.Name == "" || (input.Author.Kind != "lead" && input.Author.Kind != "worker") {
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
	threadID := ""
	if input.PartID != "" {
		_, thread, _, err := partChannels(ctx, tx, principal, input.ProjectID, input.PartID)
		if err != nil {
			return err
		}
		threadID = thread.ID
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE channel_id=? AND author_id=? AND client_id=?)", channel.ID, input.Author.ID, input.ClientID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return tx.Commit()
	}
	_, err = s.persistMessage(ctx, tx, principal, Message{ChannelID: channel.ID, ProjectChannelID: threadID, ClientID: input.ClientID,
		Author: input.Author, Kind: "text", Text: input.Text, RequesterID: principal}, "")
	return err
}
