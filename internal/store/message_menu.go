package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func (s *Store) EditMessage(ctx context.Context, principal, id, text string) (Message, error) {
	if strings.TrimSpace(text) == "" {
		return Message{}, ErrInvalid
	}
	return s.mutateMessage(ctx, principal, id, func(tx *sql.Tx, message Message) error {
		if message.Author.Kind != "operator" || message.Author.ID != principal || message.Deleted || message.Action != nil {
			return ErrInvalid
		}
		_, err := tx.ExecContext(ctx, `
UPDATE messages SET body=?,edited_at=?,consumed_before=(consumed_before OR EXISTS(SELECT 1 FROM handled_inputs WHERE message_id=?))
WHERE id=?`, text, time.Now().UTC().Format(time.RFC3339Nano), id, id)
		return err
	})
}

func (s *Store) DeleteMessage(ctx context.Context, principal, id string) (Message, error) {
	return s.mutateMessage(ctx, principal, id, func(tx *sql.Tx, message Message) error {
		if message.Author.Kind != "operator" || message.Author.ID != principal || message.Action != nil {
			return ErrInvalid
		}
		_, err := tx.ExecContext(ctx, `
UPDATE messages SET deleted=1,pinned=0,edited_at=?,consumed_before=(consumed_before OR EXISTS(SELECT 1 FROM handled_inputs WHERE message_id=?))
WHERE id=? AND NOT deleted`, time.Now().UTC().Format(time.RFC3339Nano), id, id)
		return err
	})
}

func (s *Store) PinMessage(ctx context.Context, principal, id string, on bool) (Message, error) {
	return s.mutateMessage(ctx, principal, id, func(tx *sql.Tx, message Message) error {
		if message.Deleted {
			return ErrInvalid
		}
		_, err := tx.ExecContext(ctx, "UPDATE messages SET pinned=? WHERE id=?", on, id)
		return err
	})
}

func (s *Store) ReactMessage(ctx context.Context, principal, id, emoji string, on bool) (Message, error) {
	if emoji == "" || len(emoji) > 64 || strings.IndexFunc(emoji, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError }) >= 0 {
		return Message{}, ErrInvalid
	}
	return s.mutateMessage(ctx, principal, id, func(tx *sql.Tx, message Message) error {
		if message.Deleted {
			return ErrInvalid
		}
		if on {
			_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO message_reactions(message_id,principal,emoji) VALUES(?,?,?)", id, principal, emoji)
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM message_reactions WHERE message_id=? AND principal=? AND emoji=?", id, principal, emoji)
		return err
	})
}

func (s *Store) mutateMessage(ctx context.Context, principal, id string, change func(*sql.Tx, Message) error) (Message, error) {
	if principal == "" || id == "" {
		return Message{}, ErrInvalid
	}
	if err := s.acquireProjectInputFence(ctx); err != nil {
		return Message{}, err
	}
	defer s.releaseProjectInputFence()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	query := "SELECT " + messageColumns + messageJoin + "WHERE m.id=?"
	message, err := scanMessage(tx.QueryRowContext(ctx, query, id), principal)
	if err != nil {
		return Message{}, err
	}
	if _, err := lookupChannel(ctx, tx, principal, message.ChannelID); err != nil {
		return Message{}, err
	}
	if err := change(tx, message); err != nil {
		return Message{}, err
	}
	message, err = scanMessage(tx.QueryRowContext(ctx, query, id), principal)
	if err != nil {
		return Message{}, err
	}
	if err := addEvent(ctx, tx, message.ChannelID, principal, "message.updated", message); err != nil {
		return Message{}, err
	}
	// Refresh visible quote projections when a source text changes.
	if message.Edited != nil || message.Deleted {
		rows, err := tx.QueryContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.reply_to=?", id)
		if err != nil {
			return Message{}, err
		}
		var replies []Message
		for rows.Next() {
			reply, err := scanMessage(rows, principal)
			if err != nil {
				rows.Close()
				return Message{}, err
			}
			replies = append(replies, reply)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Message{}, err
		}
		rows.Close()
		for _, reply := range replies {
			if err := addEvent(ctx, tx, reply.ChannelID, principal, "message.updated", reply); err != nil {
				return Message{}, err
			}
		}
	}
	return message, s.commitEvents(tx)
}

func (s *Store) MarkMessageUnread(ctx context.Context, principal, id string) (Channel, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	var channelID string
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT channel_id,seq FROM messages WHERE id=?", id).Scan(&channelID, &seq); err != nil {
		return Channel{}, recordError(err)
	}
	channel, err := lookupChannel(ctx, tx, principal, channelID)
	if err != nil {
		return Channel{}, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO read_positions(principal,channel_id,seq,unread_anchor) VALUES(?,?,?,?)
ON CONFLICT(principal,channel_id) DO UPDATE SET seq=excluded.seq,unread_anchor=excluded.unread_anchor`,
		principal, channelID, seq-1, seq); err != nil {
		return Channel{}, err
	}
	channel, err = lookupChannel(ctx, tx, principal, channelID)
	if err != nil {
		return Channel{}, err
	}
	if err := addEvent(ctx, tx, channelID, principal, "channel.updated", channel); err != nil {
		return Channel{}, err
	}
	return channel, s.commitEvents(tx)
}
