package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

func ProjectPartID(projectID string, milestone int, logicalID string) string {
	return projectID + ":" + strconv.Itoa(milestone) + ":" + logicalID
}

func milestoneID(projectID string, index int) string {
	return projectID + ":" + strconv.Itoa(index)
}

func listProjectRecords[T any](ctx context.Context, q querier, table string) ([]T, error) {
	return readRecords[T](ctx, q, "SELECT data FROM "+table+" ORDER BY rowid")
}

func readRecords[T any](ctx context.Context, q querier, statement string, args ...any) ([]T, error) {
	return queryAll(ctx, q, readRecord[T], statement, args...)
}

func readRecord[T any](row scanner) (T, error) {
	var item T
	var data []byte
	if err := row.Scan(&data); err != nil {
		return item, recordError(err)
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return item, err
	}
	return item, nil
}

func (s *Store) SaveProjectPlan(ctx context.Context, projectID string, plan ProjectPlan) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, projectChannel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return err
		}

		var currentMilestone, currentRevision int
		err = tx.QueryRowContext(ctx, "SELECT milestone,revision FROM project_projection_heads WHERE project_id=?", projectID).
			Scan(&currentMilestone, &currentRevision)
		if err == nil && (plan.Milestone < currentMilestone ||
			(plan.Milestone == currentMilestone && plan.Revision <= currentRevision)) {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO project_projection_heads(project_id,milestone,revision) VALUES(?,?,?)
ON CONFLICT(project_id) DO UPDATE SET milestone=excluded.milestone,revision=excluded.revision`,
			projectID, plan.Milestone, plan.Revision); err != nil {
			return err
		}

		for _, milestone := range plan.Milestones {
			milestone.ID, milestone.ProjectID = milestoneID(projectID, milestone.Index), projectID
			if err := writeMilestone(ctx, tx, projectChannel.ID, milestone); err != nil {
				return err
			}
		}

		if err := dropMilestones(ctx, tx, projectChannel.ID, projectID, len(plan.Milestones)); err != nil {
			return err
		}

		prior, err := readRecords[Part](ctx, tx,
			"SELECT data FROM project_parts WHERE project_id=? AND milestone=?", projectID, plan.Milestone)
		if err != nil {
			return err
		}
		previous := make(map[string]Part, len(prior))
		for _, part := range prior {
			previous[part.ID] = part
		}
		keep := make(map[string]bool, len(plan.Keep))
		for _, id := range plan.Keep {
			keep[id] = true
		}

		// Every part has its worker from the start, so the operator and the
		// other agents can write to it before it runs.
		named := make(map[string]bool, len(plan.Parts))
		for id := range keep {
			named[previous[id].Worker] = true
		}
		card := PlanCard{Rev: plan.Revision, Parts: make([]PlanPart, 0, len(plan.Parts))}
		current := make(map[string]bool, len(plan.Parts))
		for _, part := range plan.Parts {
			part.ProjectID, part.Milestone = projectID, plan.Milestone
			running := false
			if old, ok := previous[part.ID]; ok && keep[part.ID] {
				part.Status, part.Worker, part.Provider, part.Model, part.Effort = old.Status, old.Worker, old.Provider, old.Model, old.Effort
				part.Note, part.Worktree, part.WaitsFor = old.Note, old.Worktree, old.WaitsFor
				worker, err := projectMember(ctx, tx, projectID, "worker:"+part.ID)
				if err != nil {
					return err
				}
				running = worker.State == "running"
			} else {
				for n := 1; part.Worker == "" || named[part.Worker]; n++ {
					part.Worker = "Worker " + strconv.Itoa(n)
				}
				named[part.Worker] = true
			}
			if err := writePart(ctx, tx, projectChannel.ID, part); err != nil {
				return err
			}
			if err := writeWorkerPresence(ctx, tx, projectChannel.ID, part, running); err != nil {
				return err
			}
			if err := ensurePartThread(ctx, tx, part); err != nil {
				return err
			}
			if previous[part.ID].ID != "" && !keep[part.ID] {
				if _, err := insertMessage(ctx, tx, Message{ChannelID: "thread:" + part.ID, ThreadOf: part.ID, Kind: "app", Author: appAuthor,
					Text: "The lead planned this part anew."}); err != nil {
					return err
				}
			}
			current[part.ID] = true
			card.Parts = append(card.Parts, PlanPart{ID: part.ID, Title: part.Title, Status: part.Status, Detail: part.CheckCommand})
		}
		for _, old := range prior {
			if current[old.ID] || old.Status == "cancelled" {
				continue
			}
			old.Status = "cancelled"
			if err := writePart(ctx, tx, projectChannel.ID, old); err != nil {
				return err
			}
			if err := writeWorkerPresence(ctx, tx, projectChannel.ID, old, false); err != nil {
				return err
			}
		}

		kind := "plan"
		chatCard := &MessageCard{Type: kind, PlanCard: &card}
		if currentMilestone == plan.Milestone && currentRevision > 0 {
			kind = "replan"
			replan := &ReplanCard{Kept: []string{}, Cancelled: []string{}, Added: []string{}}
			for _, part := range card.Parts {
				if keep[part.ID] {
					replan.Kept = append(replan.Kept, part.Title)
				} else {
					replan.Added = append(replan.Added, part.Title)
				}
			}
			for _, part := range prior {
				if !current[part.ID] && part.Status != "cancelled" {
					replan.Cancelled = append(replan.Cancelled, part.Title)
				}
			}
			if len(replan.Cancelled)+len(replan.Added) == 0 {
				return nil // only a later milestone changed, which the Lead tells them
			}
			chatCard.Type, chatCard.ReplanCard = kind, replan
		}

		previousPins, err := readRecords[string](ctx, tx,
			"SELECT json_quote(id) FROM messages WHERE channel_id=? AND pinned AND kind IN ('plan','replan')", projectChannel.ID)
		if err != nil {
			return err
		}
		for _, id := range previousPins {
			if _, err := tx.ExecContext(ctx, "UPDATE messages SET pinned=0 WHERE id=?", id); err != nil {
				return err
			}
			old, err := queryMessage(ctx, tx, "WHERE m.id=?", id)
			if err != nil {
				return err
			}
			if err := addEvent(ctx, tx, projectChannel.ID, "message.updated", old); err != nil {
				return err
			}
		}
		if _, err := insertMessage(ctx, tx, Message{
			ChannelID: projectChannel.ID, Author: appAuthor, Kind: kind,
			Card: chatCard, Pinned: true,
		}); err != nil {
			return err
		}
		return nil
	})
}

func writeMilestone(ctx context.Context, tx *sql.Tx, channelID string, milestone Milestone) error {
	was, err := readRecord[Milestone](tx.QueryRowContext(ctx, "SELECT data FROM project_milestones WHERE id=?", milestone.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	milestone.Clock = was.Clock
	return saveRecord(ctx, tx, channelID, "milestone.updated", milestone, `INSERT INTO project_milestones(id,project_id,number,data)
VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, milestone.ID, milestone.ProjectID, milestone.Index)
}

// dropMilestones takes the milestones after last off the project's roadmap.
func dropMilestones(ctx context.Context, tx *sql.Tx, channelID, projectID string, last int) error {
	gone, err := readRecords[Milestone](ctx, tx, "DELETE FROM project_milestones WHERE project_id=? AND number>? RETURNING data", projectID, last)
	for _, milestone := range gone {
		milestone.State = "dropped"
		err = errors.Join(err, addEvent(ctx, tx, channelID, "milestone.updated", milestone))
	}
	return err
}

func writePart(ctx context.Context, tx *sql.Tx, channelID string, part Part) error {
	return saveRecord(ctx, tx, channelID, "part.updated", part, `INSERT INTO project_parts(id,project_id,milestone,data)
VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, part.ID, part.ProjectID, part.Milestone)
}

// saveRecord upserts a projection row, its JSON last, and publishes it.
func saveRecord(ctx context.Context, tx *sql.Tx, channelID, event string, record any, upsert string, keys ...any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, upsert, append(keys, data)...); err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, event, record)
}

func ensurePartThread(ctx context.Context, tx *sql.Tx, part Part) error {
	channelID := "thread:" + part.ID
	changes, err := tx.ExecContext(ctx, `
INSERT INTO channels(id,kind,project_id,title,part_id) VALUES(?,'project',?,?,?)
ON CONFLICT(id) DO UPDATE SET title=excluded.title WHERE channels.title<>excluded.title`,
		channelID, part.ProjectID, part.Title, part.ID)
	if err != nil {
		return err
	}
	count, err := changes.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	channel, err := lookupChannel(ctx, tx, channelID)
	if err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "channel.updated", channel)
}

func (s *Store) UpdatePart(ctx context.Context, update Part) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, projectChannel, err := lookupProjectChannel(ctx, tx, update.ProjectID)
		if err != nil {
			return err
		}
		part, err := readRecord[Part](tx.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", update.ID, update.ProjectID))
		if err != nil {
			return err
		}
		part.Status, part.Note, part.WaitsFor = update.Status, update.Note, update.WaitsFor
		if update.Provider != "" {
			part.Provider, part.Model = update.Provider, update.Model
		}
		if update.Worktree != "" {
			part.Worktree = update.Worktree
		}
		if err := writePart(ctx, tx, projectChannel.ID, part); err != nil {
			return err
		}
		return writeWorkerPresence(ctx, tx, projectChannel.ID, part, part.Status == "running")
	})
}

// PartWaits is what a milestone's parts wait for, by the part's ID.
func (s *Store) PartWaits(ctx context.Context, projectID string, milestone int) (map[string]string, error) {
	parts, err := readRecords[Part](ctx, s.db, `SELECT data FROM project_parts
WHERE project_id=? AND milestone=? AND json_extract(CAST(data AS TEXT),'$.waitsFor') IS NOT NULL`, projectID, milestone)
	waits := make(map[string]string, len(parts))
	for _, part := range parts {
		waits[part.ID] = part.WaitsFor
	}
	return waits, err
}

// writeWorkerPresence shows a part's worker: running, waiting for its first
// or next turn, or offline once its part is finished or cancelled.
func writeWorkerPresence(ctx context.Context, tx *sql.Tx, channelID string, part Part, running bool) error {
	was, err := projectMember(ctx, tx, part.ProjectID, "worker:"+part.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	state, doing := "waiting", part.Title
	switch {
	case part.Status == "merged" || part.Status == "cancelled":
		state, doing = "offline", ""
	case running:
		state = "running"
	}
	err = writeMember(ctx, tx, channelID, Member{
		ID: "worker:" + part.ID, ProjectID: part.ProjectID, Name: part.Worker, Kind: "worker",
		Provider: part.Provider, Model: part.Model, Effort: part.Effort, State: state, Doing: doing,
		Clock: was.run(state == "running"),
	})
	return errors.Join(err, runMilestone(ctx, tx, part))
}

func (s *Store) UpdateMember(ctx context.Context, member Member) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, projectChannel, err := lookupProjectChannel(ctx, tx, member.ProjectID)
		if err != nil {
			return err
		}
		return writeMember(ctx, tx, projectChannel.ID, member)
	})
}

func writeMember(ctx context.Context, tx *sql.Tx, channelID string, member Member) error {
	return saveRecord(ctx, tx, channelID, "member.updated", member, `INSERT INTO project_members(id,project_id,data)
VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, member.ID, member.ProjectID)
}

func (s *Store) RecordPartCheck(ctx context.Context, input PartCheckInput) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, thread, part, err := partChannels(ctx, tx, input.ProjectID, input.PartID)
		if err != nil {
			return err
		}
		_, err = insertMessage(ctx, tx, Message{
			ChannelID: thread.ID, ThreadOf: part.ID, Kind: "check", Author: appAuthor,
			Card: &MessageCard{Type: "check", PartCheckCard: &PartCheckCard{Part: part.Title, CheckSummary: input.Check}},
		})
		return err
	})
}

func (s *Store) SendPartMessage(ctx context.Context, input PartMessageInput) error {
	if strings.TrimSpace(input.Text) == "" {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, thread, _, err := partChannels(ctx, tx, input.ProjectID, input.PartID)
		if err != nil {
			return err
		}
		if _, err := messageByClient(ctx, tx, thread.ID, input.Author.ID, input.ClientID); !errors.Is(err, ErrNotFound) {
			return err
		}
		_, err = insertMessage(ctx, tx, Message{
			ChannelID: thread.ID, ThreadOf: input.PartID, ClientID: input.ClientID, Kind: "text", Text: input.Text, Author: input.Author,
		})
		return err
	})
}

// PartReport is what a part's worker last reported, with its check, or
// nothing when the worker has more to do: the part's thread goes on after the
// check, or someone has written to the worker since.
func (s *Store) PartReport(ctx context.Context, projectID, partID string) (report string, check CheckSummary, err error) {
	project, thread, _, err := partChannels(ctx, s.db, projectID, partID)
	if err != nil {
		return "", check, err
	}
	messages, err := listMessages(ctx, s.db, project.ID, partID, false, 0, 40)
	for _, message := range slices.Backward(messages) {
		switch {
		case message.TargetMemberID == "worker:"+partID:
			return "", CheckSummary{}, err
		case message.ChannelID != thread.ID:
		case check.Command != "":
			return message.Text, check, err
		case message.Kind != "check":
			return "", check, err
		default:
			check = message.Card.CheckSummary
		}
	}
	return "", CheckSummary{}, err
}

func partChannels(ctx context.Context, q querier, projectID, partID string) (Channel, Channel, Part, error) {
	_, projectChannel, err := lookupProjectChannel(ctx, q, projectID)
	if err != nil {
		return Channel{}, Channel{}, Part{}, err
	}
	part, err := readRecord[Part](q.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", partID, projectID))
	if err != nil {
		return Channel{}, Channel{}, Part{}, err
	}
	thread, err := lookupChannel(ctx, q, "thread:"+partID)
	return projectChannel, thread, part, err
}

// SetPartWorker shows whether a part's worker runs, and with which model. It
// returns the worker.
func (s *Store) SetPartWorker(ctx context.Context, projectID, partID string, running bool, provider, model, effort string) (Member, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (Member, error) {
		channel, _, part, err := partChannels(ctx, tx, projectID, partID)
		if err != nil {
			return Member{}, err
		}
		if provider != "" {
			part.Provider, part.Model, part.Effort = provider, model, effort
			if err := writePart(ctx, tx, channel.ID, part); err != nil {
				return Member{}, err
			}
		}
		if err := writeWorkerPresence(ctx, tx, channel.ID, part, running); err != nil {
			return Member{}, err
		}
		return projectMember(ctx, tx, projectID, "worker:"+partID)
	})
}

// ResetPresence shows no member as running, after the app started.
func (s *Store) ResetPresence(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE project_milestones SET data=CAST(json_remove(CAST(data AS TEXT),'$.since') AS BLOB)"); err != nil {
			return err // when their last run ended is unknown
		}
		members, err := listProjectRecords[Member](ctx, tx, "project_members")
		if err != nil {
			return err
		}
		for _, member := range members {
			if member.State != "running" {
				continue
			}
			_, channel, err := lookupProjectChannel(ctx, tx, member.ProjectID)
			if err != nil {
				return err
			}
			member.Since = time.Time{} // when it ended is unknown
			member.State = map[string]string{"worker": "waiting", "lead": "idle"}[member.Kind]
			if member.State == "" {
				member.State = "offline" // the Tester or the Reviewer
			}
			if err := writeMember(ctx, tx, channel.ID, member); err != nil {
				return err
			}
		}
		return nil
	})
}
