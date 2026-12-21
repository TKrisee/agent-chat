package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
)

// WorkerImage holds a validated snapshot, never a path for the store to reopen.
type WorkerImage struct {
	name, mime string
	data       []byte
}

func NewWorkerImage(name string, data []byte) (WorkerImage, error) {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\") ||
		!utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
		len(name) > 240 || len(data) == 0 || len(data) > MaxAttachmentBytes {
		return WorkerImage{}, ErrInvalid
	}
	format := strings.ToLower(filepath.Ext(name))
	switch format {
	case ".png", ".jpg", ".jpeg", ".webp":
	default:
		return WorkerImage{}, ErrInvalid
	}
	if format == ".jpg" {
		format = ".jpeg"
	}
	// Bound decompressed memory before checking the entire image. A header or
	// file extension alone is insufficient to identify a usable attachment.
	data = bytes.Clone(data)
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || "."+kind != format || cfg.Width < 1 || cfg.Height < 1 ||
		cfg.Width > 8192 || cfg.Height > 8192 || cfg.Width*cfg.Height > 16<<20 {
		return WorkerImage{}, ErrInvalid
	}
	img, decoded, err := image.Decode(bytes.NewReader(data))
	if err != nil || decoded != kind || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return WorkerImage{}, ErrInvalid
	}
	return WorkerImage{name: name, mime: "image/" + kind, data: data}, nil
}

type WorkerImageInput struct {
	ChannelID, ClientID, Text string
	SourceID                  string
	Author                    Author
	Images                    []WorkerImage
}

// PendingImageRequest checks the originating operator message before accepting
// a costly image turn. The delivery transaction rechecks it before consumption.
func (s *Store) PendingImageRequest(ctx context.Context, principal, channel, sourceID string) (bool, error) {
	return pendingImageRequest(ctx, s.db, principal, channel, sourceID)
}

func pendingImageRequest(ctx context.Context, q querier, principal, channel, sourceID string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m
LEFT JOIN handled_inputs h ON h.message_id=m.id
WHERE m.id=? AND m.channel_id=? AND m.author_id=? AND m.author_kind='operator'
AND NOT m.deleted AND h.message_id IS NULL)`, sourceID, channel, principal).Scan(&pending)
	return pending, err
}

// SendWorkerImages posts a one-off worker result directly to its source chat.
func (s *Store) SendWorkerImages(ctx context.Context, principal string, input WorkerImageInput) (Message, error) {
	if principal == "" || input.ChannelID == "" || input.ClientID == "" || input.Author.Kind != "worker" ||
		input.Author.ID == "" || input.Author.Name == "" || len(input.Images) == 0 {
		return Message{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	channel, err := lookupChannel(ctx, tx, principal, input.ChannelID)
	if err != nil {
		return Message{}, err
	}
	if channel.Kind != "shop" && channel.Kind != "project" {
		return Message{}, ErrInvalid
	}
	existing, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+
		"WHERE m.author_id=? AND m.channel_id=? AND m.client_id=?", input.Author.ID, channel.ID, input.ClientID), principal)
	if err == nil {
		return existing, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return Message{}, err
	}
	if input.SourceID != "" {
		pending, err := pendingImageRequest(ctx, tx, principal, channel.ID, input.SourceID)
		if err != nil {
			return Message{}, err
		}
		if !pending {
			return Message{}, ErrNotFound
		}
		accepted, err := markInput(ctx, tx, input.SourceID)
		if err != nil {
			return Message{}, err
		}
		if !accepted {
			return Message{}, ErrInvalid
		}
	}
	message, err := insertWorkerMessage(ctx, tx, principal, channel.ID, Message{
		ChannelID: channel.ID, ClientID: input.ClientID, Author: input.Author, RequesterID: principal,
		Kind: "text", Text: input.Text,
	}, input.Images)
	if err != nil {
		return Message{}, err
	}
	return message, s.commitEvents(tx)
}

// For threads the attachment belongs to the project channel, just like uploads.
// Bytes, message and the final event payload become visible in the same commit.
func insertWorkerMessage(ctx context.Context, tx *sql.Tx, principal, channel string, message Message, images []WorkerImage) (Message, error) {
	if len(images) > MaxAttachments || len(images) != 0 && message.Author.Kind != "worker" {
		return Message{}, ErrInvalid
	}
	message, err := insertMessage(ctx, tx, principal, message, "")
	if err != nil || len(images) == 0 {
		return message, err
	}
	remaining := MaxAttachmentBytes
	for position, img := range images {
		if len(img.data) == 0 || len(img.data) > remaining {
			return Message{}, ErrInvalid
		}
		remaining -= len(img.data)
		a := Attachment{ID: "attachment-" + rand.Text(), Name: img.name, MIME: img.mime, Kind: "image", Size: len(img.data)}
		a.URL = "/api/attachments/" + a.ID
		if _, err := tx.ExecContext(ctx, `
INSERT INTO attachments(id,channel_id,principal,name,mime,kind,size,data,message_id,position)
VALUES(?,?,?,?,?,?,?,?,?,?)`, a.ID, channel, principal, a.Name, a.MIME, a.Kind, a.Size, img.data, message.ID, position); err != nil {
			return Message{}, err
		}
		message.Attachments = append(message.Attachments, a)
	}
	return message, writeEvent(ctx, tx, message.Seq, message)
}
