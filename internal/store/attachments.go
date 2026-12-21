package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"path/filepath"
	"strings"
	"time"
)

const MaxAttachmentBytes = 50_000_000
const MaxAttachments = 10

type Attachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int    `json:"size"`
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

type AttachmentEntry struct {
	Attachment
	MessageID  string    `json:"messageId"`
	ChannelID  string    `json:"channelId"`
	At         time.Time `json:"at"`
	AuthorName string    `json:"authorName"`
}

type AttachmentPage struct {
	Attachments []AttachmentEntry `json:"attachments"`
	NextBefore  int64             `json:"nextBefore,string,omitempty"`
}

func (s *Store) SaveAttachment(ctx context.Context, principal, channel, name, mime, kind string, data []byte) (Attachment, error) {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || strings.TrimSpace(name) == "" || len(name) > 240 || strings.ContainsAny(name, "\r\n\x00") || len(data) > MaxAttachmentBytes {
		return Attachment{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Attachment{}, err
	}
	defer tx.Rollback()
	c, err := lookupChannel(ctx, tx, principal, channel)
	if err != nil {
		return Attachment{}, err
	}
	if c.Kind == "thread" {
		_, c, err = lookupProjectChannel(ctx, tx, principal, c.ProjectID)
		if err != nil {
			return Attachment{}, err
		}
	}
	a := Attachment{ID: "attachment-" + rand.Text(), Name: name, MIME: mime, Kind: kind, Size: len(data)}
	a.URL = "/api/attachments/" + a.ID
	if _, err := tx.ExecContext(ctx, "INSERT INTO attachments(id,channel_id,principal,name,mime,kind,size,data) VALUES(?,?,?,?,?,?,?,?)", a.ID, c.ID, principal, a.Name, a.MIME, a.Kind, a.Size, data); err != nil {
		return Attachment{}, err
	}
	return a, tx.Commit()
}

func claimAttachment(ctx context.Context, tx *sql.Tx, principal, channel, messageID, id string, position int) (Attachment, error) {
	var a Attachment
	err := tx.QueryRowContext(ctx, `
UPDATE attachments SET message_id=?,position=? WHERE id=? AND principal=? AND channel_id=? AND message_id IS NULL
RETURNING id,name,mime,size,kind`, messageID, position, id, principal, channel).
		Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind)
	a.URL = "/api/attachments/" + a.ID
	return a, recordError(err)
}

func (s *Store) AttachmentContent(ctx context.Context, principal, id string) (Attachment, []byte, error) {
	var a Attachment
	var data []byte
	err := s.db.QueryRowContext(ctx, `
SELECT a.id,a.name,a.mime,a.size,a.kind,a.data
FROM attachments a JOIN channels c ON c.id=a.channel_id LEFT JOIN projects p ON p.id=c.project_id
LEFT JOIN messages m ON m.id=a.message_id
WHERE a.id=? AND (p.owner_id=? OR (c.kind='shop' AND a.principal=?)) AND (m.id IS NULL OR NOT m.deleted)`, id, principal, principal).
		Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind, &data)
	a.URL = "/api/attachments/" + a.ID
	return a, data, recordError(err)
}

func (s *Store) ListAttachments(ctx context.Context, principal, projectID string, before int64, limit int) (AttachmentPage, error) {
	if projectID == "" || before < 0 || !validLimit(limit) {
		return AttachmentPage{}, ErrInvalid
	}
	page := AttachmentPage{Attachments: []AttachmentEntry{}}
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id,a.name,a.mime,a.size,a.kind,m.id,m.channel_id,m.created_at,m.author_name,a.rowid
FROM attachments a JOIN messages m ON m.id=a.message_id JOIN channels c ON c.id=m.channel_id JOIN projects p ON p.id=c.project_id
WHERE p.id=? AND p.owner_id=? AND NOT m.deleted AND (?=0 OR a.rowid<?)
ORDER BY a.rowid DESC LIMIT ?`, projectID, principal, before, before, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var previous int64
	for rows.Next() {
		if len(page.Attachments) == limit {
			page.NextBefore = previous
			break
		}
		var a AttachmentEntry
		var date string
		if err := rows.Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind, &a.MessageID, &a.ChannelID, &date, &a.AuthorName, &previous); err != nil {
			return page, err
		}
		a.URL = "/api/attachments/" + a.ID
		a.At, err = time.Parse(time.RFC3339Nano, date)
		if err != nil {
			return page, err
		}
		page.Attachments = append(page.Attachments, a)
	}
	return page, rows.Err()
}
