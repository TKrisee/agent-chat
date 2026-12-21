package store

import (
	"context"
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
}

type SearchPage struct {
	Hits       []SearchHit `json:"hits"`
	NextBefore int64       `json:"nextBefore,string,omitempty"`
}

func (s *Store) Search(ctx context.Context, principal, query, projectID string, before int64, limit int) (SearchPage, error) {
	query = strings.TrimSpace(query)
	if principal == "" || len(query) > 200 || before < 0 || !validLimit(limit) {
		return SearchPage{}, ErrInvalid
	}
	page := SearchPage{Hits: []SearchHit{}}
	if query == "" {
		return page, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id,m.channel_id,coalesce(c.project_id,''),coalesce(nullif(m.routed_part,''),c.part_id,''),
m.kind,m.created_at,m.body,m.seq,
coalesce(json_extract(m.card,'$.commit'),json_extract(m.card,'$.mergeCommit'),''),
coalesce((SELECT name FROM attachments a WHERE a.message_id=m.id AND instr(lower(a.name),lower(?))>0 ORDER BY a.position LIMIT 1),
  (SELECT value FROM json_each(m.card,'$.changedFiles') WHERE instr(lower(value),lower(?))>0 LIMIT 1),'')
FROM messages m JOIN channels c ON c.id=m.channel_id LEFT JOIN projects p ON p.id=c.project_id
WHERE (c.kind='shop' OR p.owner_id=?) AND (?='' OR p.id=?) AND (?=0 OR m.seq<?) AND NOT m.deleted
AND (instr(lower(m.body),lower(?))>0 OR instr(lower(cast(m.card AS TEXT)),lower(?))>0 OR EXISTS(SELECT 1 FROM attachments a WHERE a.message_id=m.id AND instr(lower(a.name),lower(?))>0) OR EXISTS(SELECT 1 FROM json_each(m.card,'$.changedFiles') WHERE instr(lower(value),lower(?))>0))
ORDER BY m.seq DESC LIMIT ?`, query, query, principal, projectID, projectID, before, before, query, query, query, query, limit+1)
	if err != nil {
		return SearchPage{}, err
	}
	defer rows.Close()
	var previous int64
	for rows.Next() {
		if len(page.Hits) == limit {
			page.NextBefore = previous
			break
		}
		var hit SearchHit
		var date string
		if err := rows.Scan(&hit.MessageID, &hit.ChannelID, &hit.ProjectID, &hit.ThreadOf, &hit.Kind, &date, &hit.Snippet, &previous, &hit.Commit, &hit.File); err != nil {
			return SearchPage{}, err
		}
		hit.At, err = time.Parse(time.RFC3339Nano, date)
		if err != nil {
			return SearchPage{}, err
		}
		hit.Snippet = shortExcerpt(hit.Snippet)
		page.Hits = append(page.Hits, hit)
	}
	return page, rows.Err()
}
