package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// PendingProjectInputs is the durable queue. Provider work is enabled by the
// application only when requested. A failed in-memory wake never loses a send.
func (s *Store) PendingProjectInputs(ctx context.Context) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+messageColumns+messageJoin+`
LEFT JOIN handled_inputs h ON h.message_id=m.id
WHERE m.author_kind='operator' AND NOT m.deleted AND m.author_id=? AND h.message_id IS NULL ORDER BY m.seq`, OperatorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		message, err := scanMessage(rows, OperatorID)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (s *Store) ProjectStates(ctx context.Context) (map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT project_id,state FROM project_states")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string][]byte)
	for rows.Next() {
		var id string
		var state []byte
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (s *Store) SaveProjectState(ctx context.Context, projectID string, state []byte) error {
	if projectID == "" || !json.Valid(state) {
		return ErrInvalid
	}
	return saveProjectState(ctx, s.db, projectID, state)
}

func (s *Store) SaveProjectStateForInput(ctx context.Context, projectID, messageID string, state []byte) error {
	if messageID == "" {
		return ErrInvalid
	}
	return s.saveStateAndWorkspace(ctx, projectID, messageID, state, nil)
}

func (s *Store) SaveProjectStateWithWorkspace(ctx context.Context, projectID, messageID string, state []byte, folders []WarmFolder) error {
	return s.saveStateAndWorkspace(ctx, projectID, messageID, state, &folders)
}

func (s *Store) saveStateAndWorkspace(ctx context.Context, projectID, messageID string, state []byte, folders *[]WarmFolder) error {
	if projectID == "" || !json.Valid(state) {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	accepted := true
	if messageID != "" {
		var belongs bool
		if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM messages m
  JOIN channels c ON c.id=m.channel_id
  JOIN projects p ON p.id=?
  LEFT JOIN project_origins o ON o.message_id=m.id
  WHERE m.id=? AND m.author_kind='operator' AND NOT m.deleted AND m.author_id=p.owner_id
    AND ((c.kind='shop' AND (o.project_id IS NULL OR o.project_id=p.id)) OR c.project_id=p.id)
)`, projectID, messageID).Scan(&belongs); err != nil {
			return err
		}
		if !belongs {
			return ErrNotFound
		}
		accepted, err = markInput(ctx, tx, messageID)
		if err != nil {
			return err
		}
	}
	if accepted {
		if err := saveProjectState(ctx, tx, projectID, state); err != nil {
			return err
		}
		if folders != nil {
			if err := setWorkspaceFolders(ctx, tx, projectID, *folders); err != nil {
				return err
			}
		}
	}
	return s.commitEvents(tx)
}

func (s *Store) MarkProjectInput(ctx context.Context, messageID string) error {
	if messageID == "" {
		return ErrInvalid
	}
	_, err := markInput(ctx, s.db, messageID)
	return err
}

type statementExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func markInput(ctx context.Context, q statementExecutor, messageID string) (bool, error) {
	result, err := q.ExecContext(ctx, `
INSERT INTO handled_inputs(message_id)
SELECT id FROM messages WHERE id=? AND author_kind='operator' AND author_id=?
ON CONFLICT(message_id) DO NOTHING`, messageID, OperatorID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func saveProjectState(ctx context.Context, q statementExecutor, projectID string, state []byte) error {
	_, err := q.ExecContext(ctx, `
INSERT INTO project_states(project_id,state) VALUES(?,?)
ON CONFLICT(project_id) DO UPDATE SET state=excluded.state`, projectID, state)
	return err
}

func (s *Store) SetProjectProgress(ctx context.Context, principal, projectID string, progress ProjectProgress) error {
	if principal == "" || projectID == "" || !validProgress(progress) {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}
	if err := persistProgress(ctx, tx, project, channel.ID, progress); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func validProgress(progress ProjectProgress) bool {
	switch progress.Status {
	case "waiting", "running", "paused", "blocked", "done":
	default:
		return false
	}
	return strings.TrimSpace(progress.StatusText) != "" && progress.Rev >= 0 &&
		(progress.Milestone == nil || (progress.Milestone.Index > 0 && progress.Milestone.Total >= progress.Milestone.Index))
}

func persistProgress(ctx context.Context, tx *sql.Tx, project Project, channelID string, progress ProjectProgress) error {
	var milestone MilestoneSummary
	if progress.Milestone != nil {
		milestone = *progress.Milestone
	}
	if progress.Status == project.Status && progress.StatusText == project.StatusText && progress.Detail == project.Detail && progress.Rev == project.Rev &&
		equalMilestone(progress.Milestone, project.Milestone) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE projects SET status=?,status_text=?,detail=?,milestone_index=?,milestone_total=?,milestone_title=?,rev=? WHERE id=?`,
		progress.Status, progress.StatusText, progress.Detail, milestone.Index, milestone.Total, milestone.Title, progress.Rev, project.ID); err != nil {
		return err
	}
	project.Detail = progress.Detail
	project.Status, project.StatusText, project.Milestone, project.Rev =
		progress.Status, progress.StatusText, progress.Milestone, progress.Rev
	return addEvent(ctx, tx, channelID, "", "project.updated", project)
}

func equalMilestone(left, right *MilestoneSummary) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func (s *Store) SaveDelivery(ctx context.Context, principal string, input DeliveryInput) (Message, error) {
	if principal == "" || input.ProjectID == "" || input.ChannelID == "" || input.Commit == "" ||
		input.Milestone < 1 || input.Total < input.Milestone || strings.TrimSpace(input.Title) == "" ||
		(input.MergedCheckSkipped && input.Check != nil) ||
		(input.Launch != nil && (!validLaunch(*input.Launch) ||
			!validLaunchReceipt(input))) {
		return Message{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	project, channel, err := lookupProjectChannel(ctx, tx, principal, input.ProjectID)
	if err != nil {
		return Message{}, err
	}
	if channel.ID != input.ChannelID || input.Folder != project.Folder {
		return Message{}, ErrInvalid
	}
	var existingID string
	err = tx.QueryRowContext(ctx, "SELECT message_id FROM deliveries WHERE project_id=? AND commit_id=?",
		input.ProjectID, input.Commit).Scan(&existingID)
	if err == nil {
		message, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.id=?", existingID), principal)
		if err != nil {
			return Message{}, err
		}
		return message, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Message{}, err
	}

	card := &MessageCard{Type: "delivery", DeliveryCard: &DeliveryCard{
		Milestone: input.Milestone, Title: input.Title, Commit: input.Commit, Folder: input.Folder, Folders: input.Folders,
		HowToRun: append([]string{}, input.HowToRun...), TryIt: append([]string{}, input.TryIt...), Check: input.Check, ChangedFiles: input.ChangedFiles, MergedCheckSkipped: input.MergedCheckSkipped,
	}}
	var message Message
	reused := false
	if input.PartialKey != "" {
		message, err = partialDeliveryMessage(ctx, tx, principal, input.ChannelID, input.PartialKey)
		switch {
		case err == nil:
			if err := updatePartialDelivery(ctx, tx, principal, &message, input.Text, input.Detail, card); err != nil {
				return Message{}, err
			}
			reused = true
		case !errors.Is(err, ErrNotFound):
			return Message{}, err
		}
	}
	if !reused {
		message, err = insertMessage(ctx, tx, principal, Message{
			ChannelID: input.ChannelID, RequesterID: input.RequesterID,
			Author: Author{Kind: "app", ID: "app", Name: "App"}, Kind: "delivery", Text: input.Text, Detail: input.Detail, Card: card,
		}, principal)
		if err != nil {
			return Message{}, err
		}
	}

	if input.Launch != nil {
		raw, err := json.Marshal(input.Launch)
		if err != nil {
			return Message{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO delivery_launches(message_id,spec) VALUES(?,?)", message.ID, raw); err != nil {
			return Message{}, err
		}
		project.Launch = launchPreview(input.Launch, input.MergedCheckSkipped)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO deliveries(project_id,commit_id,message_id) VALUES(?,?,?)",
		input.ProjectID, input.Commit, message.ID); err != nil {
		return Message{}, err
	}
	if !reused {
		if err := insertInbox(ctx, tx, principal, message, "delivery", input.Title); err != nil {
			return Message{}, err
		}
	}
	if err := writeMilestone(ctx, tx, channel.ID, Milestone{
		ID: milestoneID(project.ID, input.Milestone), ProjectID: project.ID, Index: input.Milestone,
		Title: input.Title, State: "done",
	}); err != nil {
		return Message{}, err
	}
	progress := ProjectProgress{
		Status: "running", StatusText: "Milestone delivered", Rev: project.Rev,
		Milestone: &MilestoneSummary{Index: input.Milestone, Total: input.Total, Title: input.Title},
	}
	if input.Done {
		progress.Status, progress.StatusText = "done", "Delivered"
	}
	if err := persistProgress(ctx, tx, project, channel.ID, progress); err != nil {
		return Message{}, err
	}
	return message, s.commitEvents(tx)
}
