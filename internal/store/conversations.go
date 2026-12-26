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

const channelColumns = `c.id,CASE WHEN c.part_id IS NULL THEN c.kind ELSE 'thread' END,coalesce(c.project_id,''),coalesce(c.part_id,''),c.title,
       coalesce(r.seq,0),
       (SELECT count(*) FROM messages m WHERE m.channel_id=c.id AND m.seq>coalesce(r.seq,0) AND (m.author_kind<>'operator' OR m.seq=r.unread_anchor)),
       (SELECT count(*) FROM messages m WHERE m.channel_id=c.id AND m.seq>coalesce(r.seq,0) AND m.mentions_me)`

const channelJoins = ` FROM channels c LEFT JOIN read_positions r ON r.channel_id=c.id `

func scanChannel(row scanner) (Channel, error) {
	var channel Channel
	err := row.Scan(&channel.ID, &channel.Kind, &channel.ProjectID, &channel.PartID, &channel.Title,
		&channel.LastReadSeq, &channel.Unread, &channel.Mentions)
	return channel, recordError(err)
}

func lookupChannel(ctx context.Context, q querier, id string) (Channel, error) {
	return scanChannel(q.QueryRowContext(ctx, "SELECT "+channelColumns+channelJoins+"WHERE c.id=?", id))
}

// ProjectChannel is the project chat a channel belongs to, which for a part's
// thread is another channel.
func (s *Store) ProjectChannel(ctx context.Context, id string) (channel string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT p.id FROM channels c JOIN channels p ON p.project_id=c.project_id AND p.part_id IS NULL WHERE c.id=?", id).Scan(&channel)
	return channel, recordError(err)
}

// CreateProject saves a project with its chat. A messageID is the Shop
// request it is for: that request is handled in the same write, so a restart
// finds the project with its first state, or the request still waiting.
func (s *Store) CreateProject(ctx context.Context, messageID string, input ProjectInput) (Project, Channel, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || !filepath.IsAbs(input.Folder) {
		return Project{}, Channel{}, ErrInvalid
	}
	project := Project{
		ID: "project-" + rand.Text(), Name: name, Initials: initials(name), Color: 1,
		Folder: filepath.Clean(input.Folder), Status: "waiting", StatusText: "Ready",
	}
	if messageID != "" {
		project.Status, project.StatusText = "running", "Reading your request"
	}
	channel := Channel{
		ID: "channel-" + rand.Text(), Kind: "project", ProjectID: project.ID, Title: project.Name,
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if messageID != "" {
			if _, err := queryMessage(ctx, tx, "WHERE m.id=? AND m.channel_id=?", messageID, ShopID); err != nil {
				return err
			}
			if marked, err := markInput(ctx, tx, messageID); err != nil {
				return err
			} else if !marked {
				return ErrInvalid
			}
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO projects(id,name,initials,color,folder,status,status_text) VALUES(?,?,?,?,?,?,?)`,
			project.ID, project.Name, project.Initials, project.Color, project.Folder,
			project.Status, project.StatusText); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO channels(id,kind,project_id,title) VALUES(?,?,?,?)",
			channel.ID, channel.Kind, channel.ProjectID, channel.Title); err != nil {
			return err
		}
		var err error
		if project, channel, err = lookupProjectChannel(ctx, tx, project.ID); err != nil {
			return err
		}
		for _, extra := range input.Extra {
			if project, err = insertProjectFolder(ctx, tx, project, extra.Path, extra.CommonDir, input.CommonDir); err != nil {
				return err
			}
		}
		if input.State != nil {
			state, err := input.State(project, channel)
			if err != nil {
				return err
			}
			if err := saveProjectState(ctx, tx, project.ID, state); err != nil {
				return err
			}
		}
		if err := addEvent(ctx, tx, channel.ID, "project.updated", project); err != nil {
			return err
		}
		if err := addEvent(ctx, tx, channel.ID, "channel.updated", channel); err != nil {
			return err
		}
		if err := writeMember(ctx, tx, channel.ID, idleLead(project.ID)); err != nil || messageID == "" {
			return err
		}
		_, err = insertMessage(ctx, tx, Message{
			ChannelID: ShopID, Kind: "app", Author: appAuthor, ProjectChannelID: channel.ID,
			Text: "Opened the project " + project.Name + ". Look there for what I understood. Nothing is built until you press Start.",
		})
		return err
	})
	return project, channel, err
}

// MoveProject saves the state of a project that hasn't started yet with the
// new folder the customer chose for it.
func (s *Store) MoveProject(ctx context.Context, projectID, folder string, state []byte) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := saveProjectState(ctx, tx, projectID, state); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET folder=? WHERE id=?", folder, projectID); err != nil {
			return err
		}
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return err
		}
		return addEvent(ctx, tx, channel.ID, "project.updated", project)
	})
}

func (s *Store) Snapshot(ctx context.Context) (Snapshot, error) {
	return readValue(ctx, s, func(tx *sql.Tx) (Snapshot, error) {
		snapshot := Snapshot{
			Me: operator(), Messages: make(map[string][]Message),
			Usage: []ProviderUsage{},
		}
		var err error
		if snapshot.Settings, err = readSettings(ctx, tx); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Seq, err = currentSequence(ctx, tx); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Projects, err = listProjects(ctx, tx); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Channels, err = listChannels(ctx, tx); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Inbox, err = listInbox(ctx, tx, "", 0, 0); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Parts, err = listProjectRecords[Part](ctx, tx, "project_parts"); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Milestones, err = listProjectRecords[Milestone](ctx, tx, "project_milestones"); err != nil {
			return Snapshot{}, err
		}
		if snapshot.Members, err = listProjectRecords[Member](ctx, tx, "project_members"); err != nil {
			return Snapshot{}, err
		}
		// An agent's reaction has its name after the emoji.
		if snapshot.Reactions, err = queryAll(ctx, tx, func(row scanner) (emoji string, err error) { return emoji, row.Scan(&emoji) }, `
SELECT r.emoji FROM message_reactions r JOIN messages m ON m.id=r.message_id
WHERE instr(r.emoji,' ')=0 GROUP BY r.emoji ORDER BY count(*) DESC,max(m.seq) DESC LIMIT 6`); err != nil {
			return Snapshot{}, err
		}
		active, _ := s.activity.view()
		snapshot.Activity = map[string]Activity{}
		for _, channel := range snapshot.Channels {
			if activity, ok := active[channel.ID]; ok {
				snapshot.Activity[channel.ID] = activity
			}
			messages, err := listMessages(ctx, tx, channel.ID, "", false, 0, 200)
			if err != nil {
				return Snapshot{}, err
			}
			snapshot.Messages[channel.ID] = messages
		}
		return snapshot, nil
	})
}

const projectColumns = `id,name,initials,color,folder,status,status_text,milestone_index,milestone_total,milestone_title,rev,detail,cost_profile,use_home_folder,warm_folders,checks_outside_sandbox,
 push, ` + projectPushAllowedSQL + `,
 COALESCE((SELECT json_extract(CAST(state AS TEXT),'$.Repository.AppCreated') FROM project_states WHERE project_id=projects.id),0),
 (SELECT json_group_object(server_id,json_object('lead',json(CASE WHEN lead THEN 'true' ELSE 'false' END),'worker',json(CASE WHEN worker THEN 'true' ELSE 'false' END))) FROM project_mcp WHERE project_id=projects.id), ` + projectRulesSQL

func scanProject(row scanner) (Project, error) {
	var project Project
	var milestone MilestoneSummary
	var mcp, folders, rules []byte
	err := row.Scan(&project.ID, &project.Name, &project.Initials, &project.Color, &project.Folder,
		&project.Status, &project.StatusText, &milestone.Index, &milestone.Total, &milestone.Title, &project.Rev, &project.Detail, &project.Profile, &project.UseHomeFolder, &folders, &project.ChecksOutsideSandbox, &project.Push, &project.PushAllowed, &project.CreatedFolder, &mcp, &rules)
	if err == nil {
		err = json.Unmarshal(rules, &project.Rules)
	}
	if err == nil && len(mcp) != 0 {
		err = json.Unmarshal(mcp, &project.MCPServers)
	}
	if err == nil && len(folders) > 0 {
		err = json.Unmarshal(folders, &project.WarmFolders)
	}
	if milestone.Index > 0 {
		project.Milestone = &milestone
	}
	project.BackupBranch = RemoveBackupBranch(project.ID)
	return project, recordError(err)
}

func lookupProjectChannel(ctx context.Context, q querier, id string) (Project, Channel, error) {
	project, err := scanProject(q.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE id=?", id))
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
	channel, err := lookupChannel(ctx, q, channelID)
	return project, channel, err
}

func listProjects(ctx context.Context, q querier) ([]Project, error) {
	projects, err := queryAll(ctx, q, scanProject, "SELECT "+projectColumns+" FROM projects ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	for i := range projects {
		if err := loadProjectFolders(ctx, q, &projects[i]); err != nil {
			return nil, err
		}
	}
	return projects, nil
}

func listChannels(ctx context.Context, q querier) ([]Channel, error) {
	return queryAll(ctx, q, scanChannel, "SELECT "+channelColumns+channelJoins+"ORDER BY c.rowid")
}

func (s *Store) MarkRead(ctx context.Context, id string, seq int64) (Channel, error) {
	if id == "" || seq < 0 {
		return Channel{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Channel, error) {
		channel, err := lookupChannel(ctx, tx, id)
		if err != nil {
			return Channel{}, err
		}
		if seq <= channel.LastReadSeq {
			return channel, nil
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
INSERT INTO read_positions(channel_id,seq) VALUES(?,?)
ON CONFLICT(channel_id) DO UPDATE SET seq=excluded.seq,unread_anchor=0`, id, seq); err != nil {
			return Channel{}, err
		}
		channel, err = lookupChannel(ctx, tx, id)
		if err != nil {
			return Channel{}, err
		}
		if err := addEvent(ctx, tx, id, "channel.updated", channel); err != nil {
			return Channel{}, err
		}
		items, err := listInbox(ctx, tx, id, previousRead, seq)
		if err != nil {
			return Channel{}, err
		}
		for _, item := range items {
			if err := addEvent(ctx, tx, id, "inbox.updated", item); err != nil {
				return Channel{}, err
			}
		}
		return channel, nil
	})
}

func operator() User {
	return User{ID: OperatorID, Name: "You", Initials: initials("You")}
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
