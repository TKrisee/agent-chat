package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

type SearchHit struct {
	MessageID string    `json:"messageId"`
	ChannelID string    `json:"channelId"`
	ProjectID string    `json:"projectId,omitempty"`
	ThreadOf  string    `json:"threadOf,omitempty"`
	Kind      string    `json:"kind"`
	At        time.Time `json:"at"`
	Snippet   string    `json:"snippet"`
	File      string    `json:"file,omitempty"`
	Commit    string    `json:"commit,omitempty"`
	Seq       int64     `json:"-"`
	Named     bool      `json:"named,omitempty"` // the one whose number was searched for
}

type SearchPage struct {
	Hits       []SearchHit `json:"hits"`
	NextBefore int64       `json:"nextBefore,string,omitempty"`
}

// Search finds what was written, newest first. A message's number, such as
// #12, finds that message before those that mention it. The number of a pressed
// answer, which has no row of its own in the chat, finds its question.
func (s *Store) Search(ctx context.Context, query, projectID string, before int64, limit int) (SearchPage, error) {
	query = strings.TrimSpace(query)
	if len(query) > 200 || before < 0 || !validLimit(limit) {
		return SearchPage{}, ErrInvalid
	}
	page := SearchPage{Hits: []SearchHit{}}
	if query == "" {
		return page, nil
	}
	var number int64
	if digits, found := strings.CutPrefix(query, "#"); found && before == 0 {
		number, _ = strconv.ParseInt(digits, 10, 64)
		if err := s.db.QueryRowContext(ctx, `
SELECT q.seq FROM messages m JOIN messages q ON q.id=json_extract(CAST(m.interaction AS TEXT),'$.Action.sourceMessageId')
WHERE m.seq=? AND json_extract(CAST(m.interaction AS TEXT),'$.Action.optionId') IS NOT NULL`, number).Scan(&number); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SearchPage{}, err
		}
	}
	hits, err := queryAll(ctx, s.db, func(row scanner) (SearchHit, error) {
		var hit SearchHit
		var date string
		if err := row.Scan(&hit.MessageID, &hit.ChannelID, &hit.ProjectID, &hit.ThreadOf, &hit.Kind, &date, &hit.Snippet, &hit.Seq, &hit.Commit, &hit.File); err != nil {
			return hit, err
		}
		hit.Snippet, hit.Named = excerpt(hit.Snippet, 160), hit.Seq == number
		var err error
		hit.At, err = time.Parse(time.RFC3339Nano, date)
		return hit, err
	}, `
SELECT m.id,m.channel_id,coalesce(c.project_id,''),coalesce(c.part_id,''),
m.kind,m.created_at,m.body,m.seq,
coalesce(json_extract(m.card,'$.commit'),''),
coalesce((SELECT name FROM attachments a WHERE a.message_id=m.id AND instr(lower(a.name),lower(?))>0 ORDER BY a.position LIMIT 1),
  (SELECT value FROM json_each(m.card,'$.changedFiles') WHERE instr(lower(value),lower(?))>0 LIMIT 1),'')
FROM messages m JOIN channels c ON c.id=m.channel_id
WHERE (?='' OR c.project_id=?) AND (?=0 OR m.seq<?) AND NOT m.deleted
AND json_extract(CAST(m.interaction AS TEXT),'$.Action.optionId') IS NULL
AND (m.seq=? OR instr(lower(m.body),lower(?))>0 OR instr(lower(cast(m.card AS TEXT)),lower(?))>0 OR EXISTS(SELECT 1 FROM attachments a WHERE a.message_id=m.id AND instr(lower(a.name),lower(?))>0) OR EXISTS(SELECT 1 FROM json_each(m.card,'$.changedFiles') WHERE instr(lower(value),lower(?))>0))
ORDER BY m.seq=? DESC,m.seq DESC LIMIT ?`, query, query, projectID, projectID, before, before, number, query, query, query, query, number, limit+1)
	if err != nil {
		return SearchPage{}, err
	}
	if len(hits) > limit {
		hits, page.NextBefore = hits[:limit], hits[limit-1].Seq
	}
	page.Hits = hits
	return page, nil
}
