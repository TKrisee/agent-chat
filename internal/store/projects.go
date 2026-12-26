package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PendingProjectInputs is the durable queue: the operator's messages, and the
// ones agents wrote to each other, that nobody has yet. Provider work is
// enabled by the application only when requested. A failed in-memory wake
// never loses a send.
func (s *Store) PendingProjectInputs(ctx context.Context) ([]Message, error) {
	return queryMessages(ctx, s.db, `
LEFT JOIN handled_inputs h ON h.message_id=m.id
WHERE h.message_id IS NULL AND NOT m.deleted AND (m.author_kind='operator' OR
 json_extract(CAST(m.interaction AS TEXT),'$.TargetMemberID')<>'') ORDER BY m.seq`)
}

func (s *Store) ProjectStates(ctx context.Context) (map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT project_id,state FROM project_states JOIN projects p ON p.id=project_id")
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

// SaveProjectState stores a project's state. The messages in inputs count as
// handled in the same write. Non-nil folders replace the workspace folders
// with the state.
func (s *Store) SaveProjectState(ctx context.Context, projectID string, inputs []string, state []byte, folders *[]WarmFolder) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, id := range inputs {
			if _, err := markInput(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := saveProjectState(ctx, tx, projectID, state); err != nil || folders == nil {
			return err
		}
		return setWorkspaceFolders(ctx, tx, projectID, *folders)
	})
}

// MarkProjectInput counts messages as handled: the agent they are for has them.
func (s *Store) MarkProjectInput(ctx context.Context, ids ...string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := markInput(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

type statementExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// markInput records a handled message once and tells the open chats that it
// no longer waits.
func markInput(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	result, err := tx.ExecContext(ctx, `
INSERT INTO handled_inputs(message_id) SELECT id FROM messages WHERE id=? ON CONFLICT(message_id) DO NOTHING`, id)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return false, err
	}
	message, err := queryMessage(ctx, tx, "WHERE m.id=?", id)
	if err != nil {
		return false, err
	}
	if message.waits() {
		err = addEvent(ctx, tx, message.ChannelID, "message.updated", message)
	}
	return true, err
}

func saveProjectState(ctx context.Context, q statementExecutor, projectID string, state []byte) error {
	result, err := q.ExecContext(ctx, `
INSERT INTO project_states(project_id,state) SELECT id,? FROM projects WHERE id=?
ON CONFLICT(project_id) DO UPDATE SET state=excluded.state`, state, projectID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) SetProjectProgress(ctx context.Context, projectID string, progress ProjectProgress) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return err
		}
		return persistProgress(ctx, tx, project, channel.ID, progress)
	})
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
	return addEvent(ctx, tx, channelID, "project.updated", project)
}

func equalMilestone(left, right *MilestoneSummary) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func (s *Store) SaveDelivery(ctx context.Context, input DeliveryInput) (Message, error) {
	if input.Commit == "" || input.Milestone < 1 || input.Total < input.Milestone || strings.TrimSpace(input.Title) == "" ||
		(input.Launch != nil && ValidateLaunch(*input.Launch) != nil) {
		return Message{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Message, error) {
		project, channel, err := lookupProjectChannel(ctx, tx, input.ProjectID)
		if err != nil {
			return Message{}, err
		}
		clientID := fmt.Sprintf("delivery:%d:%s", input.Milestone, input.Commit) // one that only packs has the commit of the one before
		if existing, err := messageByClient(ctx, tx, channel.ID, appAuthor.ID, clientID); !errors.Is(err, ErrNotFound) {
			return existing, err
		}
		message, err := insertMessage(ctx, tx, Message{
			ChannelID: channel.ID, ClientID: clientID,
			Author: appAuthor, Kind: "delivery", Text: input.Text, MentionsMe: true,
			Card: &MessageCard{Type: "delivery", DeliveryCard: &DeliveryCard{
				Title: input.Title, Milestone: input.Milestone, Commit: input.Commit, Folder: project.Folder, Folders: input.Folders,
				TryIt: append([]string{}, input.TryIt...), Check: input.Check, ChangedFiles: input.ChangedFiles, MergedCheckSkipped: input.MergedCheckSkipped,
			}},
		})
		if err != nil {
			return Message{}, err
		}
		if input.Launch != nil {
			raw, err := json.Marshal(input.Launch)
			if err != nil {
				return Message{}, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO delivery_launches(message_id,spec) VALUES(?,?)", message.ID, raw); err != nil {
				return Message{}, err
			}
		}
		if err := insertInbox(ctx, tx, message, "delivery", input.Title); err != nil {
			return Message{}, err
		}
		if err := writeMilestone(ctx, tx, channel.ID, Milestone{
			ID: milestoneID(project.ID, input.Milestone), ProjectID: project.ID, Index: input.Milestone,
			Name: input.Name, Title: input.Title, State: "done",
		}); err != nil {
			return Message{}, err
		}
		if err := dropMilestones(ctx, tx, channel.ID, project.ID, input.Total); err != nil {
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
		return message, nil
	})
}
