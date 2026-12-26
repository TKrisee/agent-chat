package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
)

// WorkerAttachment holds validated bytes, never a path for the store to reopen.
type WorkerAttachment struct {
	name, mime, kind string
	data             []byte
}

func validWorkerAttachmentName(name string) bool {
	return strings.TrimSpace(name) != "" && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, "/\\") && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0 && len(name) <= 240
}

func NewWorkerAttachment(name string, data []byte) (WorkerAttachment, error) {
	if !validWorkerAttachmentName(name) || len(data) > MaxAttachmentBytes {
		return WorkerAttachment{}, ErrInvalid
	}
	mime, kind := AttachmentType(name, data)
	return WorkerAttachment{name: name, mime: mime, kind: kind, data: bytes.Clone(data)}, nil
}

func (a WorkerAttachment) Size() int { return len(a.data) }

// File is the attachment's name and content.
func (a WorkerAttachment) File() (string, []byte) { return a.name, a.data }

// WorkerImage is a fully decoded, bounds-checked native image attachment.
type WorkerImage struct{ attachment WorkerAttachment }

// File is the image's name and content.
func (i WorkerImage) File() (string, []byte) { return i.attachment.File() }

// PNG is the image's content as a PNG.
func (i WorkerImage) PNG() ([]byte, error) {
	picture, format, err := image.Decode(bytes.NewReader(i.attachment.data))
	if err != nil || format == "png" {
		return i.attachment.data, err
	}
	var data bytes.Buffer
	err = png.Encode(&data, picture)
	return data.Bytes(), err
}

func imageAttachments(images []WorkerImage) []WorkerAttachment {
	var list []WorkerAttachment
	for _, image := range images {
		list = append(list, image.attachment)
	}
	return list
}

func NewWorkerImage(name string, data []byte) (WorkerImage, error) {
	if !validWorkerAttachmentName(name) || len(data) == 0 || len(data) > MaxAttachmentBytes {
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
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return WorkerImage{}, ErrInvalid
	}
	return WorkerImage{WorkerAttachment{name: name, mime: "image/" + kind, kind: "image", data: data}}, nil
}

type WorkerImageInput struct {
	ChannelID, ClientID, Text string
	SourceID                  string
	Author                    Author
	Images                    []WorkerImage
}

// SendWorkerImages posts a one-off worker result directly to its source chat.
func (s *Store) SendWorkerImages(ctx context.Context, input WorkerImageInput) (Message, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		channel, err := lookupChannel(ctx, tx, input.ChannelID)
		if err != nil {
			return Message{}, err
		}
		if existing, err := messageByClient(ctx, tx, channel.ID, input.Author.ID, input.ClientID); !errors.Is(err, ErrNotFound) {
			return existing, err
		}
		if input.SourceID != "" {
			if _, err := markInput(ctx, tx, input.SourceID); err != nil {
				return Message{}, err
			}
		}
		message, err := insertWorkerMessage(ctx, tx, channel.ID, Message{
			ChannelID: channel.ID, ClientID: input.ClientID, Author: input.Author,
			Kind: "text", Text: input.Text,
		}, imageAttachments(input.Images))
		if err != nil {
			return Message{}, err
		}
		return message, nil
	})
}

// For threads the attachment belongs to the project channel, just like uploads.
// Bytes, message and the final event payload become visible in the same commit.
func insertWorkerMessage(ctx context.Context, tx *sql.Tx, channel string, message Message, attachments []WorkerAttachment) (Message, error) {
	if len(attachments) > MaxAttachments {
		return Message{}, ErrInvalid
	}
	message, err := insertMessage(ctx, tx, message)
	if err != nil || len(attachments) == 0 {
		return message, err
	}
	remaining := MaxAttachmentBytes
	for position, file := range attachments {
		if len(file.data) > remaining {
			return Message{}, ErrInvalid
		}
		remaining -= len(file.data)
		a := Attachment{ID: "attachment-" + rand.Text(), Name: file.name, MIME: file.mime, Kind: file.kind, Size: len(file.data)}
		a.URL = "/api/attachments/" + a.ID
		if _, err := tx.ExecContext(ctx, `
INSERT INTO attachments(id,channel_id,name,mime,kind,size,data,message_id,position)
VALUES(?,?,?,?,?,?,?,?,?)`, a.ID, channel, a.Name, a.MIME, a.Kind, a.Size, file.data, message.ID, position); err != nil {
			return Message{}, err
		}
		message.Attachments = append(message.Attachments, a)
	}
	return message, writeEvent(ctx, tx, message.Seq, message)
}
