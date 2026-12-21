package store

import (
	"context"
	"database/sql"
	"strings"
)

func activeSkillByName(ctx context.Context, tx *sql.Tx, name string) (SkillStatus, error) {
	if len(name) > 63 || strings.TrimSpace(name) != name {
		return SkillStatus{}, ErrInvalid
	}
	switch strings.ToLower(name) {
	case "stop", "pause", "resume", "model", "open":
		return SkillStatus{}, ErrInvalid
	}
	items, err := skillRecords[SkillStatus](ctx, tx, "SELECT data FROM skill_library WHERE state='active'")
	if err != nil {
		return SkillStatus{}, err
	}
	var selected SkillStatus
	ambiguous := false
	canonical := ""
	switch normalized := strings.ToLower(name); normalized {
	case "status", "how", "why", "teach", "correct":
		canonical = SeedSkillID(normalized)
	}
	for _, item := range items {
		if item.External || !strings.EqualFold(item.Name, name) {
			continue
		}
		if canonical != "" && item.ID == canonical {
			if item.Version == "" {
				return SkillStatus{}, ErrInvalid
			}
			return item, nil
		}
		if selected.ID != "" {
			ambiguous = true
		}
		selected = item
	}
	if (canonical != "" && !strings.EqualFold(name, "status")) || ambiguous {
		return SkillStatus{}, ErrInvalid
	}

	if selected.ID == "" || selected.Version == "" {
		return SkillStatus{}, ErrInvalid
	}
	return selected, nil
}

func (s *Store) InvocationReply(ctx context.Context, principal string, message Message) (string, error) {
	if message.ReplyTo == nil {
		return "", nil
	}
	var text string
	err := s.db.QueryRowContext(ctx, `
SELECT r.body FROM messages m JOIN messages r ON r.id=m.reply_to
JOIN channels c ON c.id=m.channel_id LEFT JOIN projects p ON p.id=c.project_id
WHERE m.id=? AND r.id=? AND m.author_id=? AND (c.kind='shop' OR p.owner_id=?) AND NOT r.deleted
`, message.ID, message.ReplyTo.MessageID, principal, principal).Scan(&text)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return text, err
}

// ForwardInvocation carries a quote-free Shop handoff into an authorized
// project, preserving the original resolved skill even after a later edit.
func (s *Store) ForwardInvocation(ctx context.Context, principal, sourceID, channelID, clientID, text string) (Message, error) {
	if sourceID == "" {
		return Message{}, ErrInvalid
	}
	return s.Send(ctx, principal, SendInput{ChannelID: channelID, ClientID: clientID, Text: text, invocationSource: sourceID})
}
