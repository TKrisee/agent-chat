package store

import (
	"context"
	"database/sql"
	"time"
)

func insertInbox(ctx context.Context, tx *sql.Tx, message Message, kind, title string) error {
	channel, err := lookupChannel(ctx, tx, message.ChannelID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_items(message_id,kind,title) VALUES(?,?,?)",
		message.ID, kind, title); err != nil {
		return err
	}
	item := InboxItem{
		ID: message.ID, MessageID: message.ID, ChannelID: channel.ID, ProjectID: channel.ProjectID,
		Kind: kind, Title: title, Preview: excerpt(message.Text, 160), At: message.At, Unread: message.Seq > channel.LastReadSeq,
	}
	return addEvent(ctx, tx, channel.ID, "inbox.updated", item)
}

func listInbox(ctx context.Context, q querier, channel string, after, before int64) ([]InboxItem, error) {
	return queryAll(ctx, q, scanInboxItem, `
SELECT i.message_id,m.channel_id,coalesce(c.project_id,''),i.kind,i.title,m.body,m.created_at,
       m.seq>coalesce(r.seq,0) AND NOT i.opened, i.resolved
FROM inbox_items i
JOIN messages m ON m.id=i.message_id
JOIN channels c ON c.id=m.channel_id
LEFT JOIN read_positions r ON r.channel_id=m.channel_id
WHERE (?='' OR m.channel_id=?) AND m.seq>? AND (?=0 OR m.seq<=?)
ORDER BY m.seq DESC`, channel, channel, after, before, before)
}

func scanInboxItem(row scanner) (InboxItem, error) {
	var item InboxItem
	var date string
	if err := row.Scan(&item.MessageID, &item.ChannelID, &item.ProjectID, &item.Kind, &item.Title,
		&item.Preview, &date, &item.Unread, &item.Resolved); err != nil {
		return item, err
	}
	item.ID = item.MessageID
	item.Preview = excerpt(item.Preview, 160)
	var err error
	item.At, err = time.Parse(time.RFC3339Nano, date)
	return item, err
}

func changeInbox(ctx context.Context, tx *sql.Tx, id string, resolve bool) (InboxItem, error) {
	var channel string
	var seq int64
	if err := tx.QueryRowContext(ctx, `
SELECT m.channel_id,m.seq FROM inbox_items i JOIN messages m ON m.id=i.message_id
WHERE i.message_id=?`, id).Scan(&channel, &seq); err != nil {
		return InboxItem{}, recordError(err)
	}
	result, err := tx.ExecContext(ctx, `
UPDATE inbox_items SET opened=1,resolved=(resolved OR ? OR kind='delivery')
WHERE message_id=? AND (NOT opened OR (NOT resolved AND (? OR kind='delivery')))`, resolve, id, resolve)
	if err != nil {
		return InboxItem{}, err
	}
	items, err := listInbox(ctx, tx, channel, seq-1, seq)
	if err != nil {
		return InboxItem{}, err
	}
	if len(items) != 1 {
		return InboxItem{}, ErrNotFound
	}
	changed, err := result.RowsAffected()
	if err == nil && changed > 0 {
		err = addEvent(ctx, tx, channel, "inbox.updated", items[0])
	}
	return items[0], err
}

func (s *Store) OpenInbox(ctx context.Context, id string) (InboxItem, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (InboxItem, error) {
		return changeInbox(ctx, tx, id, false)
	})
}
