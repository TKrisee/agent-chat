package store

import (
	"cmp"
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
m.created_at,m.kind,m.body,m.ping,m.mentions_me,m.seq,m.card,coalesce(m.linked_channel_id,''),
coalesce((SELECT part_id FROM channels WHERE id=m.channel_id),''),
m.interaction,m.detail,
EXISTS(SELECT 1 FROM handled_inputs WHERE message_id=m.id),
m.pinned,m.deleted,m.edited_at,m.consumed_before,
coalesce(r.id,''),coalesce(r.seq,0),coalesce(r.author_name,''),coalesce(r.author_kind,''),coalesce(nullif(r.body,''),'/'||nullif(json_extract(CAST(r.interaction AS TEXT),'$.Skill'),''),''),coalesce(r.deleted,0),
EXISTS(SELECT 1 FROM attachments WHERE message_id=r.id AND NOT r.deleted),
(SELECT json_group_array(json_object('id',id,'name',name,'mime',mime,'kind',kind,'size',size,'url','/api/attachments/'||id))
 FROM (SELECT * FROM attachments WHERE message_id=m.id AND NOT m.deleted ORDER BY position)),
(SELECT json_group_array(emoji) FROM (SELECT emoji FROM message_reactions WHERE message_id=m.id ORDER BY emoji))`

const messageJoin = ` FROM messages m LEFT JOIN messages r ON r.id=m.reply_to `

func scanMessage(row scanner) (Message, error) {
	var message Message
	var date, editedAt string
	var consumedBefore, replyDeleted, handled bool
	var rawReactions, rawAttachments []byte
	var reactions []string
	var reply ReplyRef
	var card, rawInteraction []byte
	err := row.Scan(&message.ID, &message.ClientID, &message.ChannelID,
		&message.Author.Kind, &message.Author.ID, &message.Author.Name, &message.Author.Provider, &message.Author.Model,
		&date, &message.Kind, &message.Text, &message.Ping, &message.MentionsMe, &message.Seq, &card, &message.ProjectChannelID,
		&message.ThreadOf, &rawInteraction, &message.Detail, &handled, &message.Pinned, &message.Deleted, &editedAt, &consumedBefore,
		&reply.MessageID, &reply.Seq, &reply.AuthorName, &reply.AuthorKind, &reply.Excerpt, &replyDeleted, &reply.HasAttachment, &rawAttachments, &rawReactions)
	if err != nil {
		return Message{}, recordError(err)
	}
	message.At, err = time.Parse(time.RFC3339Nano, date)
	if err != nil {
		return Message{}, err
	}
	if err := json.Unmarshal(rawAttachments, &message.Attachments); err != nil {
		return Message{}, err
	}
	if err := json.Unmarshal(rawReactions, &reactions); err != nil {
		return Message{}, err
	}
	message.Reactions = make([]Reaction, len(reactions))
	for i, reaction := range reactions {
		message.Reactions[i].Emoji, message.Reactions[i].By, _ = strings.Cut(reaction, " ")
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
		message.TargetMemberID, message.Action = interaction.TargetMemberID, interaction.Action
		message.Skill, message.Folder = interaction.Skill, interaction.Folder
		if !message.Deleted {
			message.Collection = interaction.Collection
		}
	}
	message.Waiting = !handled && message.waits()
	if reply.MessageID != "" {
		if replyDeleted {
			reply.AuthorName, reply.Excerpt = "Unavailable", "Message unavailable"
		} else {
			reply.Excerpt = excerpt(reply.Excerpt, 160)
		}
		message.ReplyTo = &reply
	}
	return message, nil
}

// waits reports whether the chat shows that the message waits until it is
// handled: one that an agent reads, and a press on Stop, Pause, Resume or
// Remove. An answer shows on its card.
func (m Message) waits() bool {
	return m.Author.Kind == "operator" && (m.Action == nil || m.Action.Kind != "answer") && !m.Deleted && m.ChannelID != ShopID
}

// ForAgent reports whether an agent reads the message, and not only the app.
func (m Message) ForAgent() bool { return m.Action == nil || m.Action.Kind == ChoiceAction }

// answerTo makes a message the answer to an agent's question. It goes to who
// asked. A press on a button or an emoji is a choice, which shows on the card.
func answerTo(question, message Message, pressed string) Message {
	message.ReplyTo, message.Action = replyTo(question), nil
	if message.TargetMemberID == "" && question.Author.Kind == "worker" {
		message.TargetMemberID = question.Author.ID
	}
	if pressed != "" {
		message.Action = &ProjectAction{Kind: ChoiceAction, SourceMessageID: question.ID, OptionID: pressed}
	}
	return message
}

// queryMessage reads the one message a WHERE clause selects.
func queryMessage(ctx context.Context, q querier, where string, args ...any) (Message, error) {
	return scanMessage(q.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+where, args...))
}

// Message is one message by ID.
func (s *Store) Message(ctx context.Context, id string) (Message, error) {
	return queryMessage(ctx, s.db, "WHERE m.id=?", id)
}

// queryMessages reads every message a WHERE clause selects.
func queryMessages(ctx context.Context, q querier, where string, args ...any) ([]Message, error) {
	return queryAll(ctx, q, func(row scanner) (Message, error) { return scanMessage(row) },
		"SELECT "+messageColumns+messageJoin+where, args...)
}

// messageByClient is the message an author already sent with a client ID,
// so a retried send returns it instead of posting twice.
func messageByClient(ctx context.Context, q querier, channel, author, clientID string) (Message, error) {
	return queryMessage(ctx, q, "WHERE m.author_id=? AND m.channel_id=? AND m.client_id=?", author, channel, clientID)
}

func (s *Store) Send(ctx context.Context, input SendInput) (Message, error) {
	if strings.TrimSpace(input.ClientID) == "" || input.ChannelID == "" {
		return Message{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		channel, err := lookupChannel(ctx, tx, input.ChannelID)
		if err != nil {
			return Message{}, err
		}
		if channel.Kind == "thread" {
			return Message{}, ErrInvalid // a part's thread is its worker's record
		}
		if existing, err := messageByClient(ctx, tx, input.ChannelID, OperatorID, input.ClientID); !errors.Is(err, ErrNotFound) {
			return existing, err
		}
		if len(input.AttachmentIDs) > MaxAttachments {
			return Message{}, ErrInvalid
		}
		if strings.TrimSpace(input.Text) == "" && input.Skill == "" && input.Action == nil && len(input.AttachmentIDs) == 0 {
			return Message{}, ErrInvalid
		}
		if err := validateRouting(ctx, tx, channel, input); err != nil {
			return Message{}, err
		}
		user := operator()
		message := Message{
			ClientID: input.ClientID, ChannelID: input.ChannelID, Author: Author{Kind: "operator", ID: OperatorID, Name: user.Name},
			Kind: "text", Text: input.Text, Ping: input.Ping, TargetMemberID: input.TargetMemberID, Action: input.Action, Skill: input.Skill,
		}
		var answers *Message
		if input.ReplyTo != "" {
			reply, err := queryMessage(ctx, tx, "JOIN channels c ON c.id=m.channel_id WHERE m.id=? AND (m.channel_id=? OR c.project_id=?)", input.ReplyTo, input.ChannelID, channel.ProjectID)
			if err != nil {
				return Message{}, err
			}
			message.ReplyTo = replyTo(reply)
			if channel.Kind == "project" && reply.Card.AgentQuestion() && reply.Card.Answered == "" && input.Skill == "" {
				pressed := ""
				if input.Action != nil {
					pressed = input.Action.OptionID
				}
				message, answers = answerTo(reply, message, pressed), &reply
			}
			// Commit project settings with the authenticated button press. The
			// engine still consumes the saved answer to continue its own work.
			if input.Action != nil && input.Action.Kind == "answer" && input.Action.SourceMessageID == reply.ID &&
				reply.Card != nil && reply.Card.QuestionCard != nil && reply.Card.QuestionCard.projectSetting() {
				if len(input.AttachmentIDs) != 0 {
					return Message{}, ErrInvalid
				}
				message, err = insertMessage(ctx, tx, message)
				if err != nil {
					return Message{}, err
				}
				_, err = resolveQuestion(ctx, tx, reply, message)
				return message, err
			}
		}
		message, err = insertMessage(ctx, tx, message)
		if err == nil && answers != nil {
			err = answerAgentQuestion(ctx, tx, *answers, message)
		}
		if err != nil || len(input.AttachmentIDs) == 0 {
			return message, err
		}
		for position, id := range input.AttachmentIDs {
			attachment, err := claimAttachment(ctx, tx, input.ChannelID, message.ID, id, position)
			if err != nil {
				return Message{}, err
			}
			message.Attachments = append(message.Attachments, attachment)
		}
		return message, writeEvent(ctx, tx, message.Seq, message)
	})
}

// SendAppMessage publishes an app-authored message to an accessible conversation.
func (s *Store) SendAppMessage(ctx context.Context, input AppMessageInput) (Message, error) {
	if input.ChannelID == "" || strings.TrimSpace(input.Text) == "" {
		return Message{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		if _, err := lookupChannel(ctx, tx, input.ChannelID); err != nil {
			return Message{}, err
		}
		if input.ClientID != "" {
			if existing, err := messageByClient(ctx, tx, input.ChannelID, "app", input.ClientID); !errors.Is(err, ErrNotFound) {
				return existing, err
			}
		}
		message := Message{
			ChannelID: input.ChannelID, ClientID: input.ClientID,
			Author: appAuthor, Kind: "app", Text: input.Text, Detail: input.Detail, MentionsMe: input.MentionOperator,
			TargetMemberID: input.TargetMemberID, Skill: input.Skill, Folder: input.Folder,
		}
		if input.ReplyTo != "" {
			source, err := queryMessage(ctx, tx, "WHERE m.id=?", input.ReplyTo)
			if err != nil {
				return Message{}, err
			}
			message.ReplyTo = replyTo(source)
		}
		message, err := insertMessage(ctx, tx, message)
		if err != nil || !input.MentionOperator {
			return message, err
		}
		return message, insertInbox(ctx, tx, message, "mention", cmp.Or(input.Title, "Slop Machine activity"))
	})
}

func insertMessage(ctx context.Context, tx *sql.Tx, message Message) (Message, error) {
	message.ID = "message-" + rand.Text()
	message.At = time.Now().UTC()
	message.Attachments = []Attachment{}
	message.Reactions = []Reaction{}
	message.Waiting = message.waits()
	seq, err := reserveEvent(ctx, tx, message.ChannelID, "message.created")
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
	if message.TargetMemberID != "" || message.Action != nil || message.Skill != "" || len(message.Collection) != 0 || message.Folder != "" {
		interaction, err = json.Marshal(messageInteraction{Skill: message.Skill, TargetMemberID: message.TargetMemberID, Action: message.Action, Collection: message.Collection, Folder: message.Folder})
		if err != nil {
			return Message{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO messages(id,seq,channel_id,client_id,author_kind,author_id,author_name,created_at,kind,body,reply_to,ping,mentions_me,card,linked_channel_id,author_provider,author_model,interaction,pinned,detail)
VALUES(?,?,?,nullif(?,''),?,?,?,?,?,?,nullif(?,''),?,?,?,nullif(?,''),?,?,?,?,?)`,
		message.ID, message.Seq, message.ChannelID, message.ClientID, message.Author.Kind,
		message.Author.ID, message.Author.Name, message.At.Format(time.RFC3339Nano),
		message.Kind, message.Text, replyID, message.Ping, message.MentionsMe, card, message.ProjectChannelID,
		message.Author.Provider, message.Author.Model, interaction, message.Pinned, message.Detail); err != nil {
		return Message{}, err
	}
	if err := writeEvent(ctx, tx, seq, message); err != nil {
		return Message{}, err
	}
	if message.Author.Kind != "operator" || message.MentionsMe {
		channel, err := lookupChannel(ctx, tx, message.ChannelID)
		if err != nil {
			return Message{}, err
		}
		if err := addEvent(ctx, tx, message.ChannelID, "channel.updated", channel); err != nil {
			return Message{}, err
		}
	}
	return message, nil
}

func (s *Store) FilterMessages(ctx context.Context, channel, threadOf string, pinned bool, before int64, limit int) ([]Message, error) {
	if channel == "" || before < 0 || !validLimit(limit) {
		return nil, ErrInvalid
	}
	return readValue(ctx, s, func(tx *sql.Tx) ([]Message, error) {
		if _, err := lookupChannel(ctx, tx, channel); err != nil {
			return nil, err
		}
		return listMessages(ctx, tx, channel, threadOf, pinned, before, limit)
	})
}

// listMessages reads a channel, or with threadOf a part's thread together
// with what the project chat said to and from its worker.
func listMessages(ctx context.Context, q querier, channel, threadOf string, pinned bool, before int64, limit int) ([]Message, error) {
	messages, err := queryMessages(ctx, q, `
WHERE (m.channel_id=? AND (?='' OR 'worker:'||? IN (m.author_id,json_extract(CAST(m.interaction AS TEXT),'$.TargetMemberID')))
  OR m.channel_id=(SELECT id FROM channels WHERE part_id=nullif(?,'')))
AND (NOT ? OR m.pinned) AND (?=0 OR m.seq<?) ORDER BY m.seq DESC LIMIT ?`,
		channel, threadOf, threadOf, threadOf, pinned, before, before, limit)
	slices.Reverse(messages)
	return messages, err
}

// replyTo quotes a message in the reply to it.
func replyTo(source Message) *ReplyRef {
	if source.Text == "" && source.Skill != "" {
		source.Text = "/" + source.Skill
	}
	return &ReplyRef{MessageID: source.ID, Seq: source.Seq, AuthorName: source.Author.Name, AuthorKind: source.Author.Kind,
		Excerpt: excerpt(source.Text, 160), HasAttachment: len(source.Attachments) > 0}
}

// excerpt puts text on one line and clips it after limit characters.
func excerpt(text string, limit int) string {
	display := []rune(strings.Join(strings.Fields(text), " "))
	if len(display) > limit {
		return string(display[:limit]) + "…"
	}
	return string(display)
}
