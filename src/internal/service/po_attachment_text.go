package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"unicode"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

const poAttachmentTextFileLimit = 24 * 1024
const poAttachmentTextTurnLimit = 48 * 1024

// Copy complete text only from persisted, authentic input files already in
// the turn's authorized context. Prefer the latest messages when space is limited.
func pinPOAttachmentText(tx *sql.Tx, messages []runtimeapi.Message) error {
	remaining := poAttachmentTextTurnLimit
	seen := map[string]bool{}
	for i := len(messages) - 1; i >= 0; i-- {
		for j := range messages[i].Attachments {
			ref := &messages[i].Attachments[j]
			ref.InlineText = nil
			if seen[ref.ID] || remaining == 0 {
				continue
			}
			evidence, err := poAttachmentText(tx, messages[i].ID, ref.ID, min(poAttachmentTextFileLimit, remaining))
			if err != nil {
				return err
			}
			if evidence != nil {
				ref.InlineText = evidence
				seen[ref.ID] = true
				remaining -= len(evidence.Text)
			}
		}
	}
	return nil
}

func poAttachmentText(tx *sql.Tx, message, attachment string, limit int) (*runtimeapi.AttachmentText, error) {
	var content []byte
	err := tx.QueryRow(`SELECT a.content FROM message_attachments link JOIN attachments a ON a.id=link.attachment_id
		JOIN messages original ON original.id=a.message_id
		WHERE link.message_id=? AND a.id=? AND original.role IN ('operator','root','worker')
		AND a.media_type IN ('text/plain','text/markdown') AND length(a.content) BETWEEN 1 AND ? LIMIT 1`,
		message, attachment, limit).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !utf8.Valid(content) {
		return nil, err
	}
	text := string(content)
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return nil, nil
		}
	}
	sum := sha256.Sum256(content)
	return &runtimeapi.AttachmentText{SHA256: hex.EncodeToString(sum[:]), Text: text}, nil
}
