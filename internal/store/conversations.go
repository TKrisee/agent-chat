package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"unicode"
)

const visibleChannel = "(c.kind='shop' OR p.owner_id=?)"

const channelColumns = `c.id,CASE WHEN c.part_id IS NULL THEN c.kind ELSE 'thread' END,coalesce(c.project_id,''),coalesce(c.part_id,''),c.title,
       coalesce(r.seq,0),
       (SELECT count(*) FROM messages m WHERE m.channel_id=c.id AND m.seq>coalesce(r.seq,0) AND (m.author_id<>? OR m.seq=r.unread_anchor)),
       (SELECT count(*) FROM messages m WHERE m.channel_id=c.id AND m.seq>coalesce(r.seq,0) AND m.mention_id=?)`

const channelJoins = ` FROM channels c LEFT JOIN projects p ON p.id=c.project_id
LEFT JOIN read_positions r ON r.channel_id=c.id AND r.principal=? `

func scanChannel(row scanner) (Channel, error) {
	var channel Channel
	err := row.Scan(&channel.ID, &channel.Kind, &channel.ProjectID, &channel.PartID, &channel.Title,
		&channel.LastReadSeq, &channel.Unread, &channel.Mentions)
	return channel, recordError(err)
}

func lookupChannel(ctx context.Context, q querier, principal, id string) (Channel, error) {
	return scanChannel(q.QueryRowContext(ctx,
		"SELECT "+channelColumns+channelJoins+"WHERE c.id=? AND "+visibleChannel,
		principal, principal, principal, id, principal))
}

func (s *Store) CreateProject(ctx context.Context, principal string, input ProjectInput) (Project, Channel, error) {
	return s.createProject(ctx, principal, "", input)
}

func (s *Store) CreateProjectForInput(ctx context.Context, principal, messageID string, input ProjectInput) (Project, Channel, error) {
	if messageID == "" {
		return Project{}, Channel{}, ErrInvalid
	}
	return s.createProject(ctx, principal, messageID, input)
}

func (s *Store) createProject(ctx context.Context, principal, messageID string, input ProjectInput) (Project, Channel, error) {
	name := strings.TrimSpace(input.Name)
	if principal == "" || name == "" || !filepath.IsAbs(input.Folder) {
		return Project{}, Channel{}, ErrInvalid
	}
	project := Project{
		ID: "project-" + rand.Text(), Name: name, Initials: initials(name), Color: 1,
		Folder: filepath.Clean(input.Folder), Status: "waiting", StatusText: "Ready", OwnerID: principal,
	}
	channel := Channel{
		ID: "channel-" + rand.Text(), Kind: "project", ProjectID: project.ID, Title: project.Name,
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Project{}, Channel{}, err
	}
	defer tx.Rollback()
	if messageID != "" {
		var existingID string
		err := tx.QueryRowContext(ctx, `
SELECT p.id FROM project_origins o JOIN projects p ON p.id=o.project_id
WHERE o.message_id=? AND p.owner_id=?`, messageID, principal).Scan(&existingID)
		if err == nil {
			project, channel, err := lookupProjectChannel(ctx, tx, principal, existingID)
			if err != nil {
				return Project{}, Channel{}, err
			}
			return project, channel, tx.Commit()
		}
		if err != sql.ErrNoRows {
			return Project{}, Channel{}, err
		}
		var valid int
		err = tx.QueryRowContext(ctx, `
SELECT 1 FROM messages WHERE id=? AND channel_id=? AND author_kind='operator' AND author_id=?`,
			messageID, ShopID, principal).Scan(&valid)
		if err != nil {
			return Project{}, Channel{}, recordError(err)
		}
		project.Status, project.StatusText = "running", "Planning"
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO projects(id,name,initials,color,folder,owner_id,status,status_text) VALUES(?,?,?,?,?,?,?,?)`,
		project.ID, project.Name, project.Initials, project.Color, project.Folder, project.OwnerID,
		project.Status, project.StatusText); err != nil {
		return Project{}, Channel{}, err
	}
	if messageID != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_origins(message_id,project_id) VALUES(?,?)", messageID, project.ID); err != nil {
			return Project{}, Channel{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO channels(id,kind,project_id,title) VALUES(?,?,?,?)",
		channel.ID, channel.Kind, channel.ProjectID, channel.Title); err != nil {
		return Project{}, Channel{}, err
	}
	if err := addEvent(ctx, tx, channel.ID, "", "project.updated", project); err != nil {
		return Project{}, Channel{}, err
	}
	if err := addEvent(ctx, tx, channel.ID, "", "channel.updated", channel); err != nil {
		return Project{}, Channel{}, err
	}
	if messageID != "" {
		if _, err := insertMessage(ctx, tx, principal, Message{
			ChannelID: ShopID, RequesterID: principal, Kind: "app",
			Author: Author{Kind: "app", ID: "app", Name: "App"},
			Text:   "Started " + project.Name + ".", ProjectChannelID: channel.ID,
		}, ""); err != nil {
			return Project{}, Channel{}, err
		}
	}
	if err := s.commitEvents(tx); err != nil {
		return Project{}, Channel{}, err
	}
	return project, channel, nil
}

func (s *Store) Snapshot(ctx context.Context, principal string) (Snapshot, error) {
	if principal == "" {
		return Snapshot{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()

	snapshot := Snapshot{
		Me: operator(principal), Messages: make(map[string][]Message),
		Usage: []any{},
	}
	if snapshot.Settings, err = readSettings(ctx, tx, principal); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Seq, err = currentSequence(ctx, tx); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Projects, err = listProjects(ctx, tx, principal); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Channels, err = listChannels(ctx, tx, principal); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Inbox, err = listInbox(ctx, tx, principal, "", 0, 0); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Parts, err = listProjectRecords[Part](ctx, tx, "project_parts", principal); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Milestones, err = listProjectRecords[Milestone](ctx, tx, "project_milestones", principal); err != nil {
		return Snapshot{}, err
	}
	if snapshot.Members, err = listProjectRecords[Member](ctx, tx, "project_members", principal); err != nil {
		return Snapshot{}, err
	}
	active, _ := s.activity.view()
	snapshot.Activity = map[string]string{}
	for _, channel := range snapshot.Channels {
		if text := active[channel.ID]; text != "" {
			snapshot.Activity[channel.ID] = text
		}
		messages, err := listMessages(ctx, tx, principal, channel.ID, 0, 200)
		if err != nil {
			return Snapshot{}, err
		}
		snapshot.Messages[channel.ID] = messages
	}
	return snapshot, tx.Commit()
}

const projectColumns = `id,name,initials,color,folder,owner_id,status,status_text,milestone_index,milestone_total,milestone_title,rev,detail,cost_profile,use_home_folder,warm_folders,checks_outside_sandbox,
 (SELECT json_group_object(server_id,json_object('lead',json(CASE WHEN lead THEN 'true' ELSE 'false' END),'worker',json(CASE WHEN worker THEN 'true' ELSE 'false' END))) FROM project_mcp WHERE project_id=projects.id)`

func scanProject(row scanner) (Project, error) {
	var project Project
	var milestone MilestoneSummary
	var mcp, folders []byte
	err := row.Scan(&project.ID, &project.Name, &project.Initials, &project.Color, &project.Folder, &project.OwnerID,
		&project.Status, &project.StatusText, &milestone.Index, &milestone.Total, &milestone.Title, &project.Rev, &project.Detail, &project.Profile, &project.UseHomeFolder, &folders, &project.ChecksOutsideSandbox, &mcp)
	if err == nil && len(mcp) != 0 {
		err = json.Unmarshal(mcp, &project.MCPServers)
	}
	if err == nil && len(folders) > 0 {
		err = json.Unmarshal(folders, &project.WarmFolders)
	}
	if milestone.Index > 0 {
		project.Milestone = &milestone
	}
	return project, recordError(err)
}

func lookupProjectChannel(ctx context.Context, q querier, principal, id string) (Project, Channel, error) {
	project, err := scanProject(q.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE id=? AND owner_id=?", id, principal))
	if err != nil {
		return Project{}, Channel{}, err
	}
	if err := loadProjectFolders(ctx, q, &project); err != nil {
		return Project{}, Channel{}, err
	}
	var channelID string
	if err := q.QueryRowContext(ctx, "SELECT id FROM channels WHERE project_id=? AND kind='project' AND part_id IS NULL", id).Scan(&channelID); err != nil {
		return Project{}, Channel{}, recordError(err)
	}
	channel, err := lookupChannel(ctx, q, principal, channelID)
	return project, channel, err
}

func listProjects(ctx context.Context, q querier, principal string) ([]Project, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE owner_id=? ORDER BY rowid", principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []Project{}
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range projects {
		if err := loadProjectFolders(ctx, q, &projects[i]); err != nil {
			return nil, err
		}
	}
	return projects, nil
}

func listChannels(ctx context.Context, q querier, principal string) ([]Channel, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+channelColumns+channelJoins+
		"WHERE "+visibleChannel+" ORDER BY c.rowid", principal, principal, principal, principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	channels := []Channel{}
	for rows.Next() {
		channel, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		channels = append(channels, channel)
	}
	return channels, rows.Err()
}

func (s *Store) MarkRead(ctx context.Context, principal, id string, seq int64) (Channel, error) {
	if principal == "" || id == "" || seq < 0 {
		return Channel{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	channel, err := lookupChannel(ctx, tx, principal, id)
	if err != nil {
		return Channel{}, err
	}
	if seq <= channel.LastReadSeq {
		return channel, tx.Commit()
	}
	current, err := currentSequence(ctx, tx)
	if err != nil {
		return Channel{}, err
	}
	if seq > current {
		return Channel{}, ErrInvalid
	}
	previousRead := channel.LastReadSeq
	if _, err := tx.ExecContext(ctx, `
INSERT INTO read_positions(principal,channel_id,seq) VALUES(?,?,?)
ON CONFLICT(principal,channel_id) DO UPDATE SET seq=excluded.seq,unread_anchor=0`, principal, id, seq); err != nil {
		return Channel{}, err
	}
	channel, err = lookupChannel(ctx, tx, principal, id)
	if err != nil {
		return Channel{}, err
	}
	if err := addEvent(ctx, tx, id, principal, "channel.updated", channel); err != nil {
		return Channel{}, err
	}
	items, err := listInbox(ctx, tx, principal, id, previousRead, seq)
	if err != nil {
		return Channel{}, err
	}
	for _, item := range items {
		if err := addEvent(ctx, tx, id, principal, "inbox.updated", item); err != nil {
			return Channel{}, err
		}
	}
	return channel, s.commitEvents(tx)
}

func operator(id string) User {
	name := "You"
	if id != OperatorID {
		name = id
	}
	return User{ID: id, Name: name, Initials: initials(name)}
}

func initials(label string) string {
	var result []rune
	for _, word := range strings.Fields(label) {
		for _, letter := range word {
			result = append(result, unicode.ToUpper(letter))
			break
		}
		if len(result) == 2 {
			break
		}
	}
	return string(result)
}
