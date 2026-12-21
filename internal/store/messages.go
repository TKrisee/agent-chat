package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const messageColumns = `m.id,coalesce(m.client_id,''),m.channel_id,m.author_kind,m.author_id,m.author_name,m.author_provider,m.author_model,
m.requester_id,m.created_at,m.kind,m.body,m.ping,m.mention_id,m.seq,m.card,coalesce(m.linked_channel_id,''),
coalesce(nullif(m.routed_part,''),(SELECT part_id FROM channels WHERE id=m.channel_id),''),
m.interaction,m.detail,
EXISTS(SELECT 1 FROM handled_inputs WHERE message_id=m.id),
EXISTS(SELECT 1 FROM messages observed WHERE observed.reply_to=m.id AND observed.author_kind IN ('lead','worker')),
m.pinned,m.deleted,m.edited_at,m.consumed_before,
coalesce(r.id,''),coalesce(r.author_name,''),coalesce(r.author_kind,''),coalesce(r.body,''),coalesce(r.deleted,0),
EXISTS(SELECT 1 FROM attachments WHERE message_id=r.id AND NOT r.deleted),
(SELECT json_group_array(json_object('id',id,'name',name,'mime',mime,'kind',kind,'size',size,'url','/api/attachments/'||id))
 FROM (SELECT * FROM attachments WHERE message_id=m.id AND NOT m.deleted ORDER BY position)),
(SELECT json_group_array(json_object('emoji',emoji,'count',n,'principals',json(active_principals)))
 FROM (SELECT emoji,count(*) n,json_group_array(principal) active_principals
 FROM message_reactions WHERE message_id=m.id GROUP BY emoji ORDER BY emoji))`

const messageJoin = ` FROM messages m LEFT JOIN messages r ON r.id=m.reply_to `

func scanMessage(row scanner, principal string) (Message, error) {
	var message Message
	var date, mention, editedAt string
	var consumedBefore, replyDeleted, handled, replied bool
	var rawReactions, rawAttachments []byte
	var reply ReplyRef
	var card, rawInteraction []byte
	err := row.Scan(&message.ID, &message.ClientID, &message.ChannelID,
		&message.Author.Kind, &message.Author.ID, &message.Author.Name, &message.Author.Provider, &message.Author.Model,
		&message.RequesterID, &date, &message.Kind, &message.Text, &message.Ping, &mention, &message.Seq, &card, &message.ProjectChannelID,
		&message.ThreadOf, &rawInteraction, &message.Detail, &handled, &replied, &message.Pinned, &message.Deleted, &editedAt, &consumedBefore,
		&reply.MessageID, &reply.AuthorName, &reply.AuthorKind, &reply.Excerpt, &replyDeleted, &reply.HasAttachment, &rawAttachments, &rawReactions)
	if err != nil {
		return Message{}, recordError(err)
	}
	message.At, err = time.Parse(time.RFC3339Nano, date)
	if err != nil {
		return Message{}, err
	}
	message.MentionsMe = mention == principal
	message.Attachments = []any{}
	if len(rawAttachments) != 0 {
		var attachments []Attachment
		if err := json.Unmarshal(rawAttachments, &attachments); err != nil {
			return Message{}, err
		}
		for _, attachment := range attachments {
			message.Attachments = append(message.Attachments, attachment)
		}
	}
	message.Reactions = []any{}
	if len(rawReactions) != 0 {
		var reactions []struct {
			Reaction
			Principals []string
		}
		if err := json.Unmarshal(rawReactions, &reactions); err != nil {
			return Message{}, err
		}
		for _, reaction := range reactions {
			message.Reactions = append(message.Reactions, Reaction{Emoji: reaction.Emoji, Count: reaction.Count, Mine: slices.Contains(reaction.Principals, principal)})
		}
	}
	if editedAt != "" {
		at, err := time.Parse(time.RFC3339Nano, editedAt)
		if err != nil {
			return Message{}, err
		}
		message.Edited = &MessageEdit{At: at, ConsumedBefore: consumedBefore}
	}
	if message.Deleted {
		message.Text = ""
	}
	if len(card) != 0 {
		message.Card = new(MessageCard)
		if err := json.Unmarshal(card, message.Card); err != nil {
			return Message{}, err
		}
	}
	if len(rawInteraction) != 0 {
		var interaction messageInteraction
		if err := json.Unmarshal(rawInteraction, &interaction); err != nil {
			return Message{}, err
		}
		if interaction.ThreadOf != "" {
			message.ThreadOf = interaction.ThreadOf
		}
		message.TargetMemberID, message.Action = interaction.TargetMemberID, interaction.Action
		message.Skill, message.SkillID, message.SkillVersion = interaction.Skill, interaction.SkillID, interaction.SkillVersion
		message.Routing, message.Steered = interaction.Routing, interaction.Steered
	}
	if message.Action != nil || (message.Skill == "" && exactControlText(message.Text)) {
		message.Routing = nil
	} else if handled && message.Routing != nil && message.Routing.State == "pending" {
		if replied {
			message.Routing.State = "received"
		} else {
			// A historical handled row can also mean skipped or stopped. It
			// proves no further dispatch is queued, but not agent receipt.
			message.Routing = nil
		}
	}
	if reply.MessageID != "" {
		reply.AuthorInitials = initials(reply.AuthorName)
		if replyDeleted {
			reply.AuthorName, reply.AuthorInitials, reply.Excerpt = "Unavailable", "", "Message unavailable"
		} else {
			reply.Excerpt = shortExcerpt(reply.Excerpt)
		}
		message.ReplyTo = &reply
	}
	return message, nil
}

func (s *Store) Send(ctx context.Context, principal string, input SendInput) (Message, error) {
	if principal == "" || strings.TrimSpace(input.ClientID) == "" || input.ChannelID == "" {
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

	channel, err := lookupChannel(ctx, tx, principal, input.ChannelID)
	if err != nil {
		return Message{}, err
	}
	if channel.Kind == "thread" {
		if input.ThreadOf == "" {
			return Message{}, ErrUnsupported
		}
		if input.ThreadOf != channel.PartID {
			return Message{}, ErrInvalid
		}
		input.ThreadOf = channel.PartID
		_, channel, err = lookupProjectChannel(ctx, tx, principal, channel.ProjectID)
		if err != nil {
			return Message{}, err
		}
		input.ChannelID = channel.ID
	}
	existing, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+
		"WHERE m.author_id=? AND m.channel_id=? AND m.client_id=?", principal, input.ChannelID, input.ClientID), principal)
	if err == nil {
		return existing, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return Message{}, err
	}
	if len(input.AttachmentIDs) > MaxAttachments {
		return Message{}, ErrInvalid
	}
	if strings.TrimSpace(input.Text) == "" && input.Skill == "" && input.invocationSource == "" && input.Action == nil && len(input.AttachmentIDs) == 0 {
		return Message{}, ErrInvalid
	}
	if err := validateRouting(ctx, tx, channel, input); err != nil {
		return Message{}, err
	}
	user := operator(principal)
	message := Message{
		ClientID: input.ClientID, ChannelID: input.ChannelID, Author: Author{Kind: "operator", ID: principal, Name: user.Name},
		RequesterID: principal, Kind: "text", Text: input.Text, Ping: input.Ping, ThreadOf: input.ThreadOf, TargetMemberID: input.TargetMemberID, Action: input.Action,
	}
	if input.invocationSource != "" {
		source, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.id=? AND m.channel_id=? AND m.author_id=? AND NOT m.deleted", input.invocationSource, ShopID, principal), principal)
		if err != nil {
			return Message{}, err
		}
		if source.Skill == "" || source.SkillID == "" || source.SkillVersion == "" || channel.Kind != "project" {
			return Message{}, ErrInvalid
		}
		message.Skill, message.SkillID, message.SkillVersion = source.Skill, source.SkillID, source.SkillVersion
	}
	if input.Skill != "" {
		skill, err := activeSkillByName(ctx, tx, input.Skill)
		if err != nil {
			return Message{}, err
		}
		message.Skill, message.SkillID, message.SkillVersion = skill.Name, skill.ID, skill.Version
	}
	if channel.Kind == "project" && input.Action == nil && (message.Skill != "" || !exactControlText(input.Text)) {
		message.Routing = &MessageRouting{State: "pending", RecipientID: input.TargetMemberID}
	}
	var mention string
	if input.ReplyTo != "" {
		reply, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+
			"WHERE m.id=? AND (m.channel_id=? OR (?<>'' AND m.channel_id=(SELECT id FROM channels WHERE part_id=? AND project_id=?)))", input.ReplyTo, input.ChannelID, input.ThreadOf, input.ThreadOf, channel.ProjectID), principal)
		if err != nil {
			return Message{}, err
		}
		message.ReplyTo = &ReplyRef{
			MessageID: reply.ID, AuthorName: reply.Author.Name, AuthorInitials: initials(reply.Author.Name),
			AuthorKind: reply.Author.Kind, Excerpt: shortExcerpt(reply.Text), HasAttachment: len(reply.Attachments) > 0,
		}
		if input.Ping && reply.Author.Kind != "app" && reply.Author.ID != principal {
			mention = reply.Author.ID
		}
	}
	if len(input.AttachmentIDs) == 0 {
		return s.persistMessage(ctx, tx, principal, message, mention)
	}
	message, err = insertMessage(ctx, tx, principal, message, mention)
	if err != nil {
		return Message{}, err
	}
	for position, id := range input.AttachmentIDs {
		attachment, err := claimAttachment(ctx, tx, principal, input.ChannelID, message.ID, id, position)
		if err != nil {
			return Message{}, err
		}
		message.Attachments = append(message.Attachments, attachment)
	}
	if err := writeEvent(ctx, tx, message.Seq, message); err != nil {
		return Message{}, err
	}
	return message, s.commitEvents(tx)
}

// SendAppMessage publishes an app-authored message to an accessible conversation.
func (s *Store) SendAppMessage(ctx context.Context, principal string, input AppMessageInput) (Message, error) {
	if principal == "" || input.ChannelID == "" || strings.TrimSpace(input.Text) == "" {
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
	if input.ProjectChannelID != "" {
		thread, err := lookupChannel(ctx, tx, principal, input.ProjectChannelID)
		if err != nil {
			return Message{}, err
		}
		if channel.Kind != "project" || thread.Kind != "thread" || channel.ProjectID != thread.ProjectID {
			return Message{}, ErrInvalid
		}
	}

	if input.ClientID != "" {
		message, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+
			"WHERE m.author_id='app' AND m.channel_id=? AND m.client_id=?", input.ChannelID, input.ClientID), principal)
		if err == nil {
			return message, tx.Commit()
		}
		if !errors.Is(err, ErrNotFound) {
			return Message{}, err
		}
	}
	message := Message{
		ChannelID: input.ChannelID, RequesterID: input.RequesterID, ClientID: input.ClientID,
		Author: Author{Kind: "app", ID: "app", Name: "App"}, Kind: "app", Text: input.Text, Detail: input.Detail, ProjectChannelID: input.ProjectChannelID,
	}
	if input.Consult != nil {
		message.Kind, message.Card = "consult", &MessageCard{Type: "consult", Consult: input.Consult}
	}
	var mention string
	if input.MentionOperator {
		mention = principal
		message, err := insertMessage(ctx, tx, principal, message, mention)
		if err != nil {
			return Message{}, err
		}
		title := strings.TrimSpace(input.Title)
		if title == "" {
			title = "Agent Chat activity"
		}
		if err := insertInbox(ctx, tx, principal, message, "mention", title); err != nil {
			return Message{}, err
		}
		return message, s.commitEvents(tx)
	}
	return s.persistMessage(ctx, tx, principal, message, mention)
}

func (s *Store) persistMessage(ctx context.Context, tx *sql.Tx, principal string, message Message, mention string) (Message, error) {
	message, err := insertMessage(ctx, tx, principal, message, mention)
	if err != nil {
		return Message{}, err
	}
	if err := s.commitEvents(tx); err != nil {
		return Message{}, err
	}
	return message, nil
}

func insertMessage(ctx context.Context, tx *sql.Tx, principal string, message Message, mention string) (Message, error) {
	message.ID = "message-" + rand.Text()
	message.At = time.Now().UTC()
	message.MentionsMe = mention == principal
	message.Attachments = []any{}
	message.Reactions = []any{}
	seq, err := reserveEvent(ctx, tx, message.ChannelID, "", "message.created")
	if err != nil {
		return Message{}, err
	}
	message.Seq = seq
	var replyID string
	if message.ReplyTo != nil {
		replyID = message.ReplyTo.MessageID
	}
	var card []byte
	if message.Card != nil {
		card, err = json.Marshal(message.Card)
		if err != nil {
			return Message{}, err
		}
	}
	var interaction []byte
	if message.ThreadOf != "" || message.TargetMemberID != "" || message.Action != nil || message.Skill != "" || message.Routing != nil || message.Steered != nil {
		interaction, err = json.Marshal(messageInteraction{Skill: message.Skill, SkillID: message.SkillID, SkillVersion: message.SkillVersion, ThreadOf: message.ThreadOf, TargetMemberID: message.TargetMemberID, Action: message.Action, Routing: message.Routing, Steered: message.Steered})
		if err != nil {
			return Message{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO messages(id,seq,channel_id,client_id,author_kind,author_id,author_name,requester_id,created_at,kind,body,reply_to,ping,mention_id,card,linked_channel_id,author_provider,author_model,interaction,routed_part,pinned,detail)
VALUES(?,?,?,nullif(?,''),?,?,?,?,?,?,?,nullif(?,''),?,?,?,nullif(?,''),?,?,?,?,?,?)`,
		message.ID, message.Seq, message.ChannelID, message.ClientID, message.Author.Kind,
		message.Author.ID, message.Author.Name, message.RequesterID, message.At.Format(time.RFC3339Nano),
		message.Kind, message.Text, replyID, message.Ping, mention, card, message.ProjectChannelID,
		message.Author.Provider, message.Author.Model, interaction, message.ThreadOf, message.Pinned, message.Detail); err != nil {
		return Message{}, err
	}
	if err := writeEvent(ctx, tx, seq, message); err != nil {
		return Message{}, err
	}
	if message.Author.ID != principal || message.MentionsMe {
		channel, err := lookupChannel(ctx, tx, principal, message.ChannelID)
		if err != nil {
			return Message{}, err
		}
		if err := addEvent(ctx, tx, message.ChannelID, principal, "channel.updated", channel); err != nil {
			return Message{}, err
		}
	}
	return message, nil
}

func (s *Store) Messages(ctx context.Context, principal, channel string, before int64, limit int) ([]Message, error) {
	return s.FilterMessages(ctx, principal, channel, "", false, before, limit)
}

func (s *Store) FilterMessages(ctx context.Context, principal, channel, threadOf string, pinned bool, before int64, limit int) ([]Message, error) {
	if principal == "" || channel == "" || before < 0 || !validLimit(limit) {
		return nil, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := lookupChannel(ctx, tx, principal, channel); err != nil {
		return nil, err
	}
	messages, err := listFilteredMessages(ctx, tx, principal, channel, threadOf, pinned, before, limit)
	if err != nil {
		return nil, err
	}
	return messages, tx.Commit()
}

func listMessages(ctx context.Context, q querier, principal, channel string, before int64, limit int) ([]Message, error) {
	return listFilteredMessages(ctx, q, principal, channel, "", false, before, limit)
}

func listFilteredMessages(ctx context.Context, q querier, principal, channel, threadOf string, pinned bool, before int64, limit int) ([]Message, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+messageColumns+messageJoin+`
WHERE (m.channel_id=? OR (?<>'' AND m.channel_id=(
    SELECT t.id FROM channels t JOIN channels p ON p.project_id=t.project_id
    WHERE t.part_id=? AND p.id=?))) AND (?='' OR m.routed_part=? OR m.channel_id=(SELECT id FROM channels WHERE part_id=?))
AND (NOT ? OR m.pinned) AND (?=0 OR m.seq<?) ORDER BY m.seq DESC LIMIT ?`,
		channel, threadOf, threadOf, channel, threadOf, threadOf, threadOf, pinned, before, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		message, err := scanMessage(rows, principal)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}
	return messages, rows.Err()
}

func shortExcerpt(text string) string {
	display := []rune(strings.Join(strings.Fields(text), " "))
	if len(display) > 160 {
		return string(display[:160]) + "…"
	}
	return string(display)
}

func exactControlText(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "stop", "pause", "resume", "/stop", "/pause", "/resume":
		return true
	default:
		return false
	}
}
