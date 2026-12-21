package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// SavePartialDelivery records publication without marking the milestone done.
func (s *Store) SavePartialDelivery(ctx context.Context, principal string, input DeliveryInput, key string) error {
	if key == "" || len(input.Folders) == 0 {
		return ErrInvalid
	}
	card := &MessageCard{Type: "delivery", DeliveryCard: &DeliveryCard{
		Milestone: input.Milestone, Title: input.Title, Folder: input.Folder, Pending: true, Folders: input.Folders,
	}}
	if _, err := s.saveInteractionCard(ctx, principal, input.ChannelID, input.RequesterID, key, input.Text, input.Title, card); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	message, err := partialDeliveryMessage(ctx, tx, principal, input.ChannelID, key)
	if err != nil {
		return err
	}
	if err := updatePartialDelivery(ctx, tx, principal, &message, input.Text, input.Detail, card); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func partialDeliveryMessage(ctx context.Context, tx *sql.Tx, principal, channel, key string) (Message, error) {
	return scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.author_id='app' AND m.channel_id=? AND m.client_id=?", channel, key), principal)
}

func updatePartialDelivery(ctx context.Context, tx *sql.Tx, principal string, message *Message, text, detail string, card *MessageCard) error {
	if message.Card == nil || message.Card.DeliveryCard == nil || message.Card.Milestone != card.Milestone {
		return ErrInvalid
	}
	if !message.Card.Pending {
		return nil
	}
	payload, err := json.Marshal(card)
	if err != nil {
		return err
	}
	prior, err := json.Marshal(message.Card)
	if err != nil {
		return err
	}
	if message.Text == text && message.Detail == detail && string(prior) == string(payload) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET body=?,detail=?,card=? WHERE id=?", text, detail, payload, message.ID); err != nil {
		return err
	}
	message.Text, message.Detail, message.Card = text, detail, card
	return addEvent(ctx, tx, message.ChannelID, principal, "message.updated", *message)
}
