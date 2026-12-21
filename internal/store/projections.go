package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

func ProjectPartID(projectID string, milestone int, logicalID string) string {
	return projectID + ":" + strconv.Itoa(milestone) + ":" + logicalID
}

func milestoneID(projectID string, index int) string {
	return projectID + ":" + strconv.Itoa(index)
}

func listProjectRecords[T any](ctx context.Context, q querier, table, principal string) ([]T, error) {
	return readRecords[T](ctx, q, "SELECT r.data FROM "+table+
		" r JOIN projects p ON p.id=r.project_id WHERE p.owner_id=? ORDER BY r.rowid", principal)
}

func readRecords[T any](ctx context.Context, q querier, statement string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []T{}
	for rows.Next() {
		item, err := readRecord[T](rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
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

func (s *Store) SaveProjectPlan(ctx context.Context, principal, projectID string, plan ProjectPlan) error {
	if principal == "" || projectID == "" || plan.Revision < 1 || plan.Milestone < 1 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, projectChannel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}

	var currentMilestone, currentRevision int
	err = tx.QueryRowContext(ctx, "SELECT milestone,revision FROM project_projection_heads WHERE project_id=?", projectID).
		Scan(&currentMilestone, &currentRevision)
	if err == nil && (plan.Milestone < currentMilestone ||
		(plan.Milestone == currentMilestone && plan.Revision <= currentRevision)) {
		return tx.Commit()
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
		if milestone.Index < 1 || strings.TrimSpace(milestone.Title) == "" {
			return ErrInvalid
		}
		switch milestone.State {
		case "done", "current", "next":
		default:
			return ErrInvalid
		}
		milestone.ID, milestone.ProjectID = milestoneID(projectID, milestone.Index), projectID
		if err := writeMilestone(ctx, tx, projectChannel.ID, milestone); err != nil {
			return err
		}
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

	card := PlanCard{Rev: plan.Revision, Parts: make([]PlanPart, 0, len(plan.Parts))}
	current := make(map[string]bool, len(plan.Parts))
	prefix := ProjectPartID(projectID, plan.Milestone, "")
	for _, part := range plan.Parts {
		if !strings.HasPrefix(part.ID, prefix) || len(part.ID) == len(prefix) || current[part.ID] ||
			strings.TrimSpace(part.Title) == "" || !validPartStatus(part.Status) {
			return ErrInvalid
		}
		part.ProjectID, part.Milestone = projectID, plan.Milestone
		if old, ok := previous[part.ID]; ok && keep[part.ID] {
			part.Status, part.Worker, part.Provider, part.Model = old.Status, old.Worker, old.Provider, old.Model
			part.Try, part.LastCmd, part.Note, part.Worktree, part.Detail = old.Try, old.LastCmd, old.Note, old.Worktree, old.Detail
		}
		if err := writePart(ctx, tx, projectChannel.ID, part); err != nil {
			return err
		}
		if err := ensurePartThread(ctx, tx, principal, part); err != nil {
			return err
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
		if err := writeWorkerPresence(ctx, tx, projectChannel.ID, old); err != nil {
			return err
		}
	}
	if currentMilestone != 0 && currentMilestone < plan.Milestone {
		history, err := readRecords[Part](ctx, tx, "SELECT data FROM project_parts WHERE project_id=? AND milestone=?", projectID, currentMilestone)
		if err != nil {
			return err
		}
		for _, part := range history {
			if err := writeWorkerPresence(ctx, tx, projectChannel.ID, Part{ID: part.ID, ProjectID: part.ProjectID,
				Worker: part.Worker, Model: part.Model, Provider: part.Provider, Status: "cancelled"}); err != nil {
				return err
			}
		}
	}

	if strings.TrimSpace(plan.Brief) != "" {
		if err := upsertProjectPin(ctx, tx, principal, projectChannel.ID, "brief", "Brief: "+plan.Brief); err != nil {
			return err
		}
	}
	if plan.Assumptions != nil {
		text := "Assumptions: - " + strings.Join(plan.Assumptions, "\n- ")
		if len(plan.Assumptions) == 0 {
			text = ""
		}
		if err := upsertProjectPin(ctx, tx, principal, projectChannel.ID, "assumptions", text); err != nil {
			return err
		}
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
		old, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.id=?", id), principal)
		if err != nil {
			return err
		}
		if err := addEvent(ctx, tx, projectChannel.ID, principal, "message.updated", old); err != nil {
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
		chatCard.Type, chatCard.ReplanCard = kind, replan
	}
	if _, err := insertMessage(ctx, tx, principal, Message{
		ChannelID: projectChannel.ID, Author: Author{Kind: "app", ID: "app", Name: "App"}, Kind: kind,
		Card: chatCard, Pinned: true,
	}, ""); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func validPartStatus(status string) bool {
	switch status {
	case "queued", "running", "fixing", "merged", "cancelled", "blocked":
		return true
	default:
		return false
	}
}

func writeMilestone(ctx context.Context, tx *sql.Tx, channelID string, milestone Milestone) error {
	data, err := json.Marshal(milestone)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO project_milestones(id,project_id,number,data) VALUES(?,?,?,?)
ON CONFLICT(id) DO UPDATE SET data=excluded.data`, milestone.ID, milestone.ProjectID, milestone.Index, data); err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "", "milestone.updated", milestone)
}

func writePart(ctx context.Context, tx *sql.Tx, channelID string, part Part) error {
	data, err := json.Marshal(part)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO project_parts(id,project_id,milestone,data) VALUES(?,?,?,?)
ON CONFLICT(id) DO UPDATE SET data=excluded.data`, part.ID, part.ProjectID, part.Milestone, data); err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "", "part.updated", part)
}

func ensurePartThread(ctx context.Context, tx *sql.Tx, principal string, part Part) error {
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
	channel, err := lookupChannel(ctx, tx, principal, channelID)
	if err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "", "channel.updated", channel)
}

func (s *Store) UpdatePart(ctx context.Context, principal string, update Part) error {
	if principal == "" || update.ProjectID == "" || update.ID == "" || !validPartStatus(update.Status) {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, projectChannel, err := lookupProjectChannel(ctx, tx, principal, update.ProjectID)
	if err != nil {
		return err
	}
	part, err := readRecord[Part](tx.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", update.ID, update.ProjectID))
	if err != nil {
		return err
	}
	part.Status, part.Try, part.Note, part.Detail = update.Status, update.Try, update.Note, update.Detail
	if update.Worker != "" {
		part.Provider, part.Model = update.Provider, update.Model
		if update.Worker == "Lead" {
			part.Worker = update.Worker
		} else if update.Status == "running" || update.Status == "fixing" {
			part.Worker, err = assignWorkerName(ctx, tx, part.ProjectID, part.ID)
			if err != nil {
				return err
			}
		}
	}
	if update.LastCmd != "" {
		part.LastCmd = update.LastCmd
	}
	if update.Worktree != "" {
		part.Worktree = update.Worktree
	}
	if err := writePart(ctx, tx, projectChannel.ID, part); err != nil {
		return err
	}
	if err := writeWorkerPresence(ctx, tx, projectChannel.ID, part); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func writeWorkerPresence(ctx context.Context, tx *sql.Tx, channelID string, part Part) error {
	if part.Worker == "" || part.Worker == "Lead" {
		return nil
	}
	state, doing := "offline", ""
	switch part.Status {
	case "fixing", "running":
		state, doing = "running", part.Title
	case "cancelled":
		state = "offline"
	}
	return writeMember(ctx, tx, channelID, Member{
		ID: "worker:" + part.ID, ProjectID: part.ProjectID, Name: part.Worker, Kind: "worker",
		Provider: part.Provider, Model: part.Model, State: state, Doing: doing,
	})
}

func (s *Store) UpdateMember(ctx context.Context, principal string, member Member) error {
	if principal == "" || member.ID == "" || member.ProjectID == "" || member.Name == "" {
		return ErrInvalid
	}
	switch member.Kind {
	case "lead", "worker":
	default:
		return ErrInvalid
	}
	switch member.State {
	case "idle", "running", "warm", "offline":
	default:
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, projectChannel, err := lookupProjectChannel(ctx, tx, principal, member.ProjectID)
	if err != nil {
		return err
	}
	if err := writeMember(ctx, tx, projectChannel.ID, member); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func writeMember(ctx context.Context, tx *sql.Tx, channelID string, member Member) error {
	data, err := json.Marshal(member)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO project_members(id,project_id,data) VALUES(?,?,?)
ON CONFLICT(id) DO UPDATE SET data=excluded.data`, member.ID, member.ProjectID, data); err != nil {
		return err
	}
	return addEvent(ctx, tx, channelID, "", "member.updated", member)
}

func (s *Store) RecordPartCheck(ctx context.Context, principal string, input PartCheckInput) error {
	if principal == "" || input.ProjectID == "" || input.PartID == "" || input.ReceiptID == "" ||
		input.Stage == "" || input.Check.Command == "" || (input.Check.Passed && (input.Check.ExitCode == nil || *input.Check.ExitCode != 0)) {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	projectChannel, thread, part, err := partChannels(ctx, tx, principal, input.ProjectID, input.PartID)
	if err != nil {
		return err
	}
	var recorded bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM part_checks WHERE part_id=? AND receipt_id=?)", part.ID, input.ReceiptID).Scan(&recorded); err != nil {
		return err
	}
	if recorded {
		return tx.Commit()
	}
	message, err := insertMessage(ctx, tx, principal, Message{
		ChannelID: thread.ID, ThreadOf: part.ID, Kind: "check", Author: Author{Kind: "app", ID: "app", Name: "App"},
		Card: &MessageCard{Type: "check", PartCheckCard: &PartCheckCard{Part: part.Title, Stage: input.Stage, CheckSummary: input.Check}},
	}, "")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO part_checks(part_id,receipt_id,message_id) VALUES(?,?,?)",
		part.ID, input.ReceiptID, message.ID); err != nil {
		return err
	}
	outcome := "failed"
	if input.Check.Passed {
		outcome = "passed"
	}
	stage := "check"
	if input.Stage == "combined" {
		stage = "combined check"
	}
	if _, err := insertMessage(ctx, tx, principal, Message{
		ChannelID: projectChannel.ID, Kind: "app", Author: Author{Kind: "app", ID: "app", Name: "App"},
		Text: part.Title + " " + stage + " " + outcome + ".", ProjectChannelID: thread.ID,
	}, ""); err != nil {
		return err
	}
	part.LastCmd = input.Check.Command
	if err := writePart(ctx, tx, projectChannel.ID, part); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func (s *Store) SendPartMessage(ctx context.Context, principal string, input PartMessageInput) error {
	if principal == "" || input.ProjectID == "" || input.PartID == "" || input.ClientID == "" ||
		strings.TrimSpace(input.Text) == "" || (input.Author.Kind != "worker" && input.Author.Kind != "lead") ||
		input.Author.ID == "" || input.Author.Name == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project, thread, _, err := partChannels(ctx, tx, principal, input.ProjectID, input.PartID)
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE channel_id=? AND author_id=? AND client_id=?)",
		thread.ID, input.Author.ID, input.ClientID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return tx.Commit()
	}
	_, err = insertWorkerMessage(ctx, tx, principal, project.ID, Message{
		ChannelID: thread.ID, ThreadOf: input.PartID, ClientID: input.ClientID, Kind: "text", Text: input.Text, Author: input.Author,
	}, input.Images)
	if err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func partChannels(ctx context.Context, q querier, principal, projectID, partID string) (Channel, Channel, Part, error) {
	_, projectChannel, err := lookupProjectChannel(ctx, q, principal, projectID)
	if err != nil {
		return Channel{}, Channel{}, Part{}, err
	}
	part, err := readRecord[Part](q.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", partID, projectID))
	if err != nil {
		return Channel{}, Channel{}, Part{}, err
	}
	thread, err := lookupChannel(ctx, q, principal, "thread:"+partID)
	return projectChannel, thread, part, err
}

func upsertProjectPin(ctx context.Context, tx *sql.Tx, principal, channel, slot, text string) error {
	clientID := "project-pin:" + slot
	message, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+messageJoin+"WHERE m.channel_id=? AND m.author_id='app' AND m.client_id=?", channel, clientID), principal)
	if errors.Is(err, ErrNotFound) {
		if text == "" {
			return nil
		}
		_, err = insertMessage(ctx, tx, principal, Message{ChannelID: channel, ClientID: clientID, Author: Author{Kind: "app", ID: "app", Name: "App"}, Kind: "app", Text: text, Pinned: true}, "")
		return err
	}
	if err != nil {
		return err
	}
	if message.Text == text && message.Pinned == (text != "") {
		return nil
	}
	message.Text, message.Pinned = text, text != ""
	if text == "" {
		message.Text = "Assumptions cleared"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET body=?,pinned=? WHERE id=?", message.Text, message.Pinned, message.ID); err != nil {
		return err
	}
	return addEvent(ctx, tx, channel, principal, "message.updated", message)
}

func assignWorkerName(ctx context.Context, tx *sql.Tx, projectID, partID string) (string, error) {
	members, err := readRecords[Member](ctx, tx, "SELECT data FROM project_members WHERE project_id=?", projectID)
	if err != nil {
		return "", err
	}
	used := make(map[int]bool)
	for _, member := range members {
		if member.Kind != "worker" || member.State != "running" {
			continue
		}
		number, ok := strings.CutPrefix(member.Name, "Worker ")
		n, err := strconv.Atoi(number)
		if !ok || err != nil || n < 1 {
			continue
		}
		if member.ID == "worker:"+partID {
			return member.Name, nil
		}
		used[n] = true
	}
	for n := 1; ; n++ {
		if !used[n] {
			return "Worker " + strconv.Itoa(n), nil
		}
	}
}

func (s *Store) PartWorkerName(ctx context.Context, principal, projectID, partID string) (string, error) {
	if _, _, err := lookupProjectChannel(ctx, s.db, principal, projectID); err != nil {
		return "", err
	}
	part, err := readRecord[Part](s.db.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", partID, projectID))
	return part.Worker, err
}

func (s *Store) StartPartWorker(ctx context.Context, principal, projectID, partID, provider, model string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	_, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return "", err
	}
	part, err := readRecord[Part](tx.QueryRowContext(ctx, "SELECT data FROM project_parts WHERE id=? AND project_id=?", partID, projectID))
	if err != nil {
		return "", err
	}
	worker, err := assignWorkerName(ctx, tx, projectID, partID)
	if err != nil {
		return "", err
	}
	part.Worker, part.Provider, part.Model = worker, provider, model
	if err := writePart(ctx, tx, channel.ID, part); err != nil {
		return "", err
	}
	part.Status = "running"
	if err := writeWorkerPresence(ctx, tx, channel.ID, part); err != nil {
		return "", err
	}
	return worker, s.commitEvents(tx)
}

func (s *Store) FinishPartWorker(ctx context.Context, principal, projectID, partID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}
	member, err := readRecord[Member](tx.QueryRowContext(ctx, "SELECT data FROM project_members WHERE id=? AND project_id=?", "worker:"+partID, projectID))
	if errors.Is(err, ErrNotFound) || (err == nil && member.State == "offline") {
		return nil
	}
	if err != nil {
		return err
	}
	member.State, member.Doing = "offline", ""
	if err := writeMember(ctx, tx, channel.ID, member); err != nil {
		return err
	}
	return s.commitEvents(tx)
}

func (s *Store) ResetWorkerPresence(ctx context.Context, principal string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	members, err := listProjectRecords[Member](ctx, tx, "project_members", principal)
	if err != nil {
		return err
	}
	for _, member := range members {
		if member.Kind != "worker" || member.State == "offline" {
			continue
		}
		_, channel, err := lookupProjectChannel(ctx, tx, principal, member.ProjectID)
		if err != nil {
			return err
		}
		member.State, member.Doing = "offline", ""
		if err := writeMember(ctx, tx, channel.ID, member); err != nil {
			return err
		}
	}
	return s.commitEvents(tx)
}
