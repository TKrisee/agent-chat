package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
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
	seq        int64
}

type AttachmentPage struct {
	Attachments []AttachmentEntry `json:"attachments"`
	NextBefore  int64             `json:"nextBefore,string,omitempty"`
}

func (s *Store) SaveAttachment(ctx context.Context, channel, name, mime, kind string, data []byte) (Attachment, error) {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || strings.TrimSpace(name) == "" || len(name) > 240 || strings.ContainsAny(name, "\r\n\x00") || len(data) > MaxAttachmentBytes {
		return Attachment{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Attachment, error) {
		c, err := lookupChannel(ctx, tx, channel)
		if err != nil {
			return Attachment{}, err
		}
		if c.Kind == "thread" {
			_, c, err = lookupProjectChannel(ctx, tx, c.ProjectID)
			if err != nil {
				return Attachment{}, err
			}
		}
		a := Attachment{ID: "attachment-" + rand.Text(), Name: name, MIME: mime, Kind: kind, Size: len(data)}
		a.URL = "/api/attachments/" + a.ID
		if _, err := tx.ExecContext(ctx, "INSERT INTO attachments(id,channel_id,name,mime,kind,size,data) VALUES(?,?,?,?,?,?,?)", a.ID, c.ID, a.Name, a.MIME, a.Kind, a.Size, data); err != nil {
			return Attachment{}, err
		}
		return a, nil
	})
}

func claimAttachment(ctx context.Context, tx *sql.Tx, channel, messageID, id string, position int) (Attachment, error) {
	var a Attachment
	err := tx.QueryRowContext(ctx, `
UPDATE attachments SET message_id=?,position=? WHERE id=? AND channel_id=? AND message_id IS NULL
RETURNING id,name,mime,size,kind`, messageID, position, id, channel).
		Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind)
	a.URL = "/api/attachments/" + a.ID
	return a, recordError(err)
}

func (s *Store) AttachmentContent(ctx context.Context, id string) (Attachment, []byte, error) {
	var a Attachment
	var data []byte
	err := s.db.QueryRowContext(ctx, `
SELECT a.id,a.name,a.mime,a.size,a.kind,a.data
FROM attachments a LEFT JOIN messages m ON m.id=a.message_id
WHERE a.id=? AND (m.id IS NULL OR NOT m.deleted)`, id).
		Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind, &data)
	a.URL = "/api/attachments/" + a.ID
	return a, data, recordError(err)
}

func (s *Store) ListAttachments(ctx context.Context, projectID string, before int64, limit int) (AttachmentPage, error) {
	if projectID == "" || before < 0 || !validLimit(limit) {
		return AttachmentPage{}, ErrInvalid
	}
	var page AttachmentPage
	entries, err := queryAll(ctx, s.db, func(row scanner) (AttachmentEntry, error) {
		var a AttachmentEntry
		var date string
		if err := row.Scan(&a.ID, &a.Name, &a.MIME, &a.Size, &a.Kind, &a.URL, &a.MessageID, &a.ChannelID, &date, &a.AuthorName, &a.seq); err != nil {
			return a, err
		}
		var err error
		a.At, err = time.Parse(time.RFC3339Nano, date)
		return a, err
	}, `
SELECT a.id,a.name,a.mime,a.size,a.kind,'/api/attachments/'||a.id,m.id,m.channel_id,m.created_at,m.author_name,a.rowid
FROM attachments a JOIN messages m ON m.id=a.message_id JOIN channels c ON c.id=m.channel_id
WHERE c.project_id=? AND NOT m.deleted AND (?=0 OR a.rowid<?)
ORDER BY a.rowid DESC LIMIT ?`, projectID, before, before, limit+1)
	if err != nil {
		return page, err
	}
	if len(entries) > limit {
		entries, page.NextBefore = entries[:limit], entries[limit-1].seq
	}
	page.Attachments = entries
	return page, nil
}

// played has the videos and sounds that browsers play, by file extension.
var played = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/mp4", ".webm": "video/webm",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".wav": "audio/wav", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".flac": "audio/flac",
}

// AttachmentType classifies operator uploads and checked worker files.
func AttachmentType(name string, data []byte) (string, string) {
	detected, extension := http.DetectContentType(data), strings.ToLower(filepath.Ext(name))
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/x-icon":
		return detected, "image"
	case "application/pdf":
		return detected, "pdf"
	case "application/zip", "application/x-gzip":
		return "application/octet-stream", "archive"
	}
	if media := played[extension]; media != "" && !strings.HasPrefix(detected, "text/") {
		kind, _, _ := strings.Cut(media, "/")
		return media, kind
	}
	if strings.HasPrefix(detected, "text/") {
		switch extension {
		case ".csv":
			return "text/plain; charset=utf-8", "csv"
		case ".go", ".ts", ".tsx", ".js", ".json", ".html", ".css", ".xml", ".sh", ".py", ".rb", ".rs":
			return "text/plain; charset=utf-8", "code"
		default:
			return "text/plain; charset=utf-8", "text"
		}
	}
	return "application/octet-stream", "other"
}
