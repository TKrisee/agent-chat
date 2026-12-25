package store

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"
)

// Rule is what the customer decided for all work on a project. Every agent
// gets the rules with its work.
type Rule struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// rulesTable is apart from schema, so that a database made before there were
// rules gets it too.
const rulesTable = `CREATE TABLE IF NOT EXISTS project_rules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	text TEXT NOT NULL,
	UNIQUE(project_id,text)
)`

const projectRulesSQL = `(SELECT json_group_array(json_object('id','rule'||id,'text',text)) FROM (SELECT id,text FROM project_rules WHERE project_id=projects.id ORDER BY id))`

// ValidRule reports whether text can be a rule: a sentence or two.
func ValidRule(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 300
}

// Rules are the project's rules, the oldest first.
func (s *Store) Rules(ctx context.Context, projectID string) ([]Rule, error) {
	project, _, err := lookupProjectChannel(ctx, s.db, projectID)
	return project.Rules, err
}

// ChangeRules drops and adds rules, and returns what changed in words.
func (s *Store) ChangeRules(ctx context.Context, projectID string, drop, add []string) (string, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (string, error) {
		var news []string
		for _, id := range drop {
			line, err := setRule(ctx, tx, projectID, id, "")
			if err != nil {
				return "", err
			}
			news = append(news, line)
		}
		for _, text := range add {
			line, err := setRule(ctx, tx, projectID, "", text)
			if err != nil {
				return "", err
			}
			news = append(news, line)
		}
		text := strings.TrimSpace(strings.Join(news, "\n"))
		if text == "" {
			return "", nil
		}
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return "", err
		}
		return text, addEvent(ctx, tx, channel.ID, "project.updated", project)
	})
}

// SetRule is the customer's own change of one rule: a new one without an ID,
// and none any more without a text. The Lead gets the app's line about it.
func (s *Store) SetRule(ctx context.Context, projectID, id, text string) (Message, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		news, err := setRule(ctx, tx, projectID, id, text)
		if err != nil {
			return Message{}, err
		}
		if news == "" {
			return Message{}, ErrInvalid
		}
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return Message{}, err
		}
		if err := addEvent(ctx, tx, channel.ID, "project.updated", project); err != nil {
			return Message{}, err
		}
		message := Message{ChannelID: channel.ID, Author: appAuthor, Kind: "app", Text: news}
		if project.Status != "done" {
			message.TargetMemberID = "lead:" + projectID
		}
		return insertMessage(ctx, tx, message)
	})
}

// setRule changes one rule and says so. It says nothing when that changes
// nothing.
func setRule(ctx context.Context, tx *sql.Tx, projectID, id, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text != "" && !ValidRule(text) {
		return "", ErrInvalid
	}
	project, _, err := lookupProjectChannel(ctx, tx, projectID)
	if err != nil {
		return "", err
	}
	before := ""
	for _, rule := range project.Rules {
		if rule.Text == text && (id == "" || rule.ID == id) {
			return "", nil
		}
		if rule.ID == id {
			before = rule.Text
		}
	}
	switch {
	case before == "" && (id != "" || text == ""):
		return "", nil // gone already
	case before == "":
		_, err = tx.ExecContext(ctx, "INSERT INTO project_rules(project_id,text) VALUES(?,?)", projectID, text)
		return "New rule: " + text, err
	case text == "":
		_, err = tx.ExecContext(ctx, "DELETE FROM project_rules WHERE project_id=? AND 'rule'||id=?", projectID, id)
		return "No longer a rule: " + before, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE OR REPLACE project_rules SET text=? WHERE project_id=? AND 'rule'||id=?", text, projectID, id)
	return "Rule changed: " + text + "\nBefore: " + before, err
}
