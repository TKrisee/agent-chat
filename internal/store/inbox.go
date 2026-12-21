package store

import (
	"context"
	"database/sql"
	"time"
)

func insertInbox(ctx context.Context, tx *sql.Tx, principal string, message Message, kind, title string) error {
	channel, err := lookupChannel(ctx, tx, principal, message.ChannelID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_items(message_id,principal,kind,title) VALUES(?,?,?,?)",
		message.ID, principal, kind, title); err != nil {
		return err
	}
	item := InboxItem{
		ID: message.ID, MessageID: message.ID, ChannelID: channel.ID, ProjectID: channel.ProjectID,
		Kind: kind, Title: title, Preview: shortExcerpt(message.Text), At: message.At, Unread: message.Seq > channel.LastReadSeq,
	}
	return addEvent(ctx, tx, channel.ID, principal, "inbox.updated", item)
}

func listInbox(ctx context.Context, q querier, principal, channel string, after, before int64) ([]InboxItem, error) {
	rows, err := q.QueryContext(ctx, `
SELECT i.message_id,m.channel_id,coalesce(c.project_id,''),i.kind,i.title,m.body,m.created_at,
       m.seq>coalesce(r.seq,0) AND NOT i.opened, i.resolved
FROM inbox_items i
JOIN messages m ON m.id=i.message_id
JOIN channels c ON c.id=m.channel_id
LEFT JOIN read_positions r ON r.channel_id=m.channel_id AND r.principal=i.principal
WHERE i.principal=? AND (?='' OR m.channel_id=?) AND m.seq>? AND (?=0 OR m.seq<=?)
ORDER BY m.seq DESC`, principal, channel, channel, after, before, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []InboxItem{}
	for rows.Next() {
		var item InboxItem
		var date string
		if err := rows.Scan(&item.MessageID, &item.ChannelID, &item.ProjectID, &item.Kind, &item.Title,
			&item.Preview, &date, &item.Unread, &item.Resolved); err != nil {
			return nil, err
		}
		item.ID = item.MessageID
		item.Preview = shortExcerpt(item.Preview)
		item.At, err = time.Parse(time.RFC3339Nano, date)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func changeInbox(ctx context.Context, tx *sql.Tx, principal, id string, resolve bool) (InboxItem, error) {
	var channel string
	var seq int64
	if err := tx.QueryRowContext(ctx, `
SELECT m.channel_id,m.seq FROM inbox_items i JOIN messages m ON m.id=i.message_id
WHERE i.message_id=? AND i.principal=?`, id, principal).Scan(&channel, &seq); err != nil {
		return InboxItem{}, recordError(err)
	}
	if _, err := lookupChannel(ctx, tx, principal, channel); err != nil {
		return InboxItem{}, err
	}
	result, err := tx.ExecContext(ctx, `
UPDATE inbox_items SET opened=1,resolved=(resolved OR ? OR kind='delivery')
WHERE message_id=? AND (NOT opened OR (NOT resolved AND (? OR kind='delivery')))`, resolve, id, resolve)
	if err != nil {
		return InboxItem{}, err
	}
	items, err := listInbox(ctx, tx, principal, channel, seq-1, seq)
	if err != nil {
		return InboxItem{}, err
	}
	if len(items) != 1 {
		return InboxItem{}, ErrNotFound
	}
	changed, err := result.RowsAffected()
	if err == nil && changed > 0 {
		err = addEvent(ctx, tx, channel, principal, "inbox.updated", items[0])
	}
	return items[0], err
}

func (s *Store) OpenInbox(ctx context.Context, principal, id string) (InboxItem, error) {
	return s.updateInbox(ctx, principal, id, false)
}

func (s *Store) ResolveInboxMessage(ctx context.Context, principal, id string) error {
	_, err := s.updateInbox(ctx, principal, id, true)
	return err
}

func (s *Store) updateInbox(ctx context.Context, principal, id string, resolve bool) (InboxItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InboxItem{}, err
	}
	defer tx.Rollback()
	item, err := changeInbox(ctx, tx, principal, id, resolve)
	if err != nil {
		return InboxItem{}, err
	}
	return item, s.commitEvents(tx)
}
