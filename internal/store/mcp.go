package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type MCPRoles struct {
	Lead   bool `json:"lead"`
	Worker bool `json:"worker"`
}

type MCPEdit struct {
	Command string             `json:"command"`
	Args    []string           `json:"args"`
	URL     string             `json:"url"`
	Env     map[string]*string `json:"env"`
	Headers map[string]*string `json:"headers"`
}

type MCPDescriptor struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Transport  string   `json:"transport"`
	Auth       string   `json:"auth"`
	Locked     bool     `json:"locked,omitempty"`
	SignedIn   *bool    `json:"signedIn,omitempty"`
	Command    string   `json:"command,omitempty"`
	Args       []string `json:"args,omitempty"`
	URL        string   `json:"url,omitempty"`
	EnvKeys    []string `json:"envKeys,omitempty"`
	HeaderKeys []string `json:"headerKeys,omitempty"`
}

// MCPRuntimeServer is a private handoff to the app-owned MCP runtime, and the
// store's own decrypted form of a server while it edits one.
type MCPRuntimeServer struct {
	ID      string            `json:"-"`
	Command string            `json:"-"`
	Args    []string          `json:"-"`
	URL     string            `json:"-"`
	Env     map[string]string `json:"-"`
	Headers map[string]string `json:"-"`
}

var mcpName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var mcpEnv = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var mcpHeader = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`)

func mcpText(text string) bool {
	return !strings.ContainsFunc(text, unicode.IsControl)
}

func (edit MCPEdit) valid() bool {
	if (edit.Command == "") == (edit.URL == "") || len(edit.Args) > 64 {
		return false
	}
	if edit.Command != "" {
		if len(edit.Command) > 4096 || strings.TrimSpace(edit.Command) != edit.Command || !mcpText(edit.Command) || edit.Headers != nil {
			return false
		}
		for _, arg := range edit.Args {
			if len(arg) > 4096 || !mcpText(arg) {
				return false
			}
		}
		return true
	}
	if edit.Args != nil || edit.Env != nil || !mcpText(edit.URL) || len(edit.URL) > 4096 {
		return false
	}
	parsed, err := url.Parse(edit.URL)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Hostname() != "" &&
		parsed.User == nil && parsed.Fragment == "" && !parsed.ForceQuery && parsed.RawQuery == "" && parsed.Opaque == ""
}

func mcpSecrets(old map[string]string, edits map[string]*string, keyPattern *regexp.Regexp, fresh, header bool) (map[string]string, error) {
	result := make(map[string]string, len(old))
	for key, value := range old {
		if fresh {
			if _, ok := edits[key]; !ok {
				return nil, ErrInvalid
			}
		}
		result[key] = value
	}
	for key, value := range edits {
		if len(key) > 128 || !keyPattern.MatchString(key) {
			return nil, ErrInvalid
		}
		if value == nil {
			delete(result, key)
			continue
		}
		if len(*value) > 8192 || strings.ContainsRune(*value, 0) || (header && !mcpText(*value)) {
			return nil, ErrInvalid
		}
		result[key] = *value
	}
	if len(result) > 64 {
		return nil, ErrInvalid
	}
	return result, nil
}

func (edit MCPEdit) destinationChanged(old MCPRuntimeServer) bool {
	return old.Command != edit.Command || old.URL != edit.URL || !slices.Equal(old.Args, edit.Args)
}

func (edit MCPEdit) merge(old MCPRuntimeServer) (MCPRuntimeServer, error) {
	changed := edit.destinationChanged(old)
	next := MCPRuntimeServer{Command: edit.Command, Args: edit.Args, URL: edit.URL}
	var err error
	if edit.Command != "" {
		next.Env, err = mcpSecrets(old.Env, edit.Env, mcpEnv, changed, false)
	} else {
		next.Headers, err = mcpSecrets(old.Headers, edit.Headers, mcpHeader, changed, true)
	}
	return next, err
}

func mcpKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

type mcpRow struct {
	id, name, revision string
	meta               mcpMetadata
}

// Close the cursor before credential I/O so chat can use the database.
func (s *Store) mcpRows(ctx context.Context, clause string, args ...any) ([]mcpRow, error) {
	return queryAll(ctx, s.db, func(scan scanner) (mcpRow, error) {
		var row mcpRow
		var data []byte
		if err := scan.Scan(&row.id, &row.name, &row.revision, &data); err != nil {
			return row, err
		}
		return row, json.Unmarshal(data, &row.meta)
	}, "SELECT m.id,m.name,m.revision,m.data FROM mcp_servers m"+clause, args...)
}

// resolveMCP reads a server's secrets, and fails when they are locked.
func (s *Store) resolveMCP(ctx context.Context, row mcpRow) (MCPRuntimeServer, error) {
	server := MCPRuntimeServer{ID: row.id, Command: row.meta.Command, Args: row.meta.Args, URL: row.meta.URL}
	if !row.meta.static() && !row.meta.signedIn() {
		return server, nil
	}
	values, err := s.loadMCPValues(ctx, row.id)
	server.Env, server.Headers = values.Env, values.Headers
	return server, err
}

// An explicit value or null replaces the old value. Read the old credentials
// only for omitted keys, so an operator can replace a missing vault item.
func (s *Store) mcpEditBase(ctx context.Context, row mcpRow, edit MCPEdit) (MCPRuntimeServer, error) {
	meta := row.meta
	keys, changes := meta.EnvKeys, edit.Env
	if edit.URL != "" {
		keys, changes = meta.HeaderKeys, edit.Headers
	}
	for _, key := range keys {
		if _, supplied := changes[key]; !supplied {
			return s.resolveMCP(ctx, row)
		}
	}
	return MCPRuntimeServer{Command: meta.Command, Args: meta.Args, URL: meta.URL}, nil
}

func (s *Store) MCPServers(ctx context.Context) ([]MCPDescriptor, error) {
	rows, err := s.mcpRows(ctx, " ORDER BY m.name,m.id")
	if err != nil {
		return nil, err
	}
	servers := make([]MCPDescriptor, 0, len(rows))
	for _, item := range rows {
		meta := item.meta
		row := MCPDescriptor{ID: item.id, Name: item.name, Command: meta.Command, Args: meta.Args, URL: meta.URL, EnvKeys: meta.EnvKeys, HeaderKeys: meta.HeaderKeys}
		_, err := s.resolveMCP(ctx, item)
		if err != nil {
			if !errors.Is(err, ErrMCPCredentialsLocked) {
				return nil, err
			}
			row.Locked = true
		}
		row.Transport = "stdio"
		if meta.URL != "" {
			row.Transport = "http"
		}
		row.Auth = "none"
		if len(row.EnvKeys) != 0 || len(row.HeaderKeys) != 0 {
			row.Auth = "static"
		}
		if meta.SignedIn != nil {
			signedIn := meta.signedIn() && !row.Locked
			row.Auth, row.SignedIn = "oauth", &signedIn
		}
		servers = append(servers, row)
	}
	return servers, nil
}

// SaveMCPServers atomically imports new definitions, or edits exactly one
// existing server by its stable ID.
func (s *Store) SaveMCPServers(ctx context.Context, id string, edits map[string]MCPEdit) (_ []MCPDescriptor, err error) {
	if len(edits) == 0 || len(edits) > 64 || (id != "" && len(edits) != 1) {
		return nil, ErrInvalid
	}
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	rows, err := s.mcpRows(ctx, "")
	if err != nil {
		return nil, err
	}
	var old mcpRow
	if i := slices.IndexFunc(rows, func(row mcpRow) bool { return row.id == id }); i >= 0 {
		old = rows[i]
		rows = slices.Delete(rows, i, i+1)
	} else if id != "" {
		return nil, ErrNotFound
	}
	type change struct {
		mcpRow
		values mcpValues
	}
	var changes []change
	targetChanged := false
	for name, edit := range edits {
		if !mcpName.MatchString(name) || !edit.valid() || slices.ContainsFunc(rows, func(row mcpRow) bool { return strings.EqualFold(row.name, name) }) {
			return nil, ErrInvalid
		}
		base, err := s.mcpEditBase(ctx, old, edit)
		if err != nil {
			return nil, err
		}
		next, err := edit.merge(base)
		if err != nil {
			return nil, err
		}
		revision := "mcp-" + rand.Text()
		row := mcpRow{id: cmp.Or(id, revision), name: name, revision: revision, meta: mcpMetadata{Command: next.Command, Args: next.Args, URL: next.URL,
			EnvKeys: mcpKeys(next.Env), HeaderKeys: mcpKeys(next.Headers)}}
		targetChanged = id != "" && edit.destinationChanged(base)
		if !targetChanged && !row.meta.static() {
			row.meta.SignedIn = old.meta.SignedIn
		}
		rows = append(rows, row)
		changes = append(changes, change{row, mcpValues{Env: next.Env, Headers: next.Headers}})
	}
	if id == "" {
		defer func() {
			for _, change := range changes {
				if err != nil && change.meta.static() {
					_ = s.vault.Remove(context.WithoutCancel(ctx), change.id)
				}
			}
		}()
	}
	for _, change := range changes {
		if change.meta.static() {
			err = s.saveMCPValues(ctx, change.id, change.values)
		} else if old.meta.static() || old.meta.signedIn() && !change.meta.signedIn() {
			err = s.removeMCPValues(ctx, id)
		}
		if err != nil {
			return nil, err
		}
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		for _, row := range changes {
			data, err := json.Marshal(row.meta)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO mcp_servers(id,name,data,revision) VALUES(?,?,?,?)
ON CONFLICT(id) DO UPDATE SET name=excluded.name,data=excluded.data,revision=excluded.revision`, row.id, row.name, data, row.revision); err != nil {
				return err
			}
		}
		// A grant approves the specific target, not a mutable registry row.
		if targetChanged {
			return revokeMCPGrants(ctx, tx, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if targetChanged {
		s.wakeForAccess()
	}
	return s.MCPServers(ctx)
}

func (s *Store) RemoveMCPServer(ctx context.Context, id string) error {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	rows, err := s.mcpRows(ctx, " WHERE m.id=?", id)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return ErrNotFound
	}
	if rows[0].meta.static() || rows[0].meta.signedIn() {
		if err := s.removeMCPValues(ctx, id); err != nil {
			return err
		}
	}
	defer s.wakeForAccess()
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := revokeMCPGrants(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM mcp_servers WHERE id=?", id)
		return err
	})
}

func revokeMCPGrants(ctx context.Context, tx *sql.Tx, id string) error {
	projects, err := queryAll(ctx, tx, func(row scanner) (string, error) {
		var project string
		err := row.Scan(&project)
		return project, err
	}, "SELECT project_id FROM project_mcp WHERE server_id=? ORDER BY project_id", id)
	if err != nil {
		return err
	}
	for _, projectID := range projects {
		before, _, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM project_mcp WHERE server_id=? AND project_id=?", id, projectID); err != nil {
			return err
		}
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if err := addEvent(ctx, tx, channel.ID, "project.updated", project); err != nil {
			return err
		}
		if err := announceMCP(ctx, tx, project, channel.ID, before.MCPServers); err != nil {
			return err
		}
	}
	return nil
}

func writeProjectMCP(ctx context.Context, tx *sql.Tx, projectID string, roles map[string]MCPRoles) error {
	if len(roles) > 256 {
		return ErrInvalid
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_mcp WHERE project_id=?", projectID); err != nil {
		return err
	}
	for id, role := range roles {
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM mcp_servers WHERE id=?", id).Scan(&exists); err != nil {
			if err == sql.ErrNoRows {
				return ErrInvalid
			}
			return err
		}
		if !role.Lead && !role.Worker {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_mcp(project_id,server_id,lead,worker) VALUES(?,?,?,?)", projectID, id, role.Lead, role.Worker); err != nil {
			return err
		}
	}
	return nil
}

// announceMCP tells the Lead which servers a project can use since before, and
// which no longer, so that it gets into the card or the plan. It says nothing
// about one that waits for a sign-in. The steps of an open card that
// asked for the server are ticked off, or open again.
func announceMCP(ctx context.Context, tx *sql.Tx, project Project, channelID string, before map[string]MCPRoles) error {
	if project.Status == "done" {
		return nil
	}
	servers := maps.Clone(before)
	if servers == nil {
		servers = map[string]MCPRoles{}
	}
	maps.Copy(servers, project.MCPServers)
	for _, id := range slices.Sorted(maps.Keys(servers)) {
		was, on := before[id], project.MCPServers[id]
		if was == on {
			continue
		}
		var name string
		var waits bool
		if err := tx.QueryRowContext(ctx, "SELECT name,coalesce(json_extract(data,'$.SignedIn')=0,0) FROM mcp_servers WHERE id=?", id).Scan(&name, &waits); err != nil {
			return err
		}
		if waits {
			continue
		}
		for _, news := range []struct {
			who  MCPRoles
			text string
		}{
			{MCPRoles{Lead: on.Lead && !was.Lead, Worker: on.Worker && !was.Worker}, " can use " + name + " now."},
			{MCPRoles{Lead: was.Lead && !on.Lead, Worker: was.Worker && !on.Worker}, " can't use " + name + " any more."},
		} {
			who := map[MCPRoles]string{{Lead: true}: "The Lead", {Worker: true}: "The workers", {Lead: true, Worker: true}: "This project"}[news.who]
			if who == "" {
				continue
			}
			message := Message{ChannelID: channelID, Author: appAuthor, Kind: "app", Text: who + news.text}
			message.TargetMemberID = "lead:" + project.ID
			if _, err := insertMessage(ctx, tx, message); err != nil {
				return err
			}
		}
		if err := tickSetup(ctx, tx, channelID, name, on.Lead && on.Worker); err != nil {
			return err
		}
	}
	return nil
}

// tickSetup marks what open cards ask for this server as done, or not. Cards
// ask for it for the Lead and the workers.
func tickSetup(ctx context.Context, tx *sql.Tx, channelID, server string, done bool) error {
	cards, err := openQuestions(ctx, tx, channelID)
	if err != nil {
		return err
	}
	for _, card := range cards {
		changed := false
		for i, step := range card.Card.Setup {
			if step.Server != nil && strings.EqualFold(*step.Server, server) && step.Done != done {
				card.Card.Setup[i].Done, changed = done, true
			}
		}
		if changed {
			if err := saveQuestionCard(ctx, tx, card); err != nil {
				return err
			}
		}
	}
	return nil
}

const mcpRoleScope = ` JOIN project_mcp pm ON pm.server_id=m.id
 WHERE pm.project_id=? AND CASE WHEN ?='lead' THEN pm.lead ELSE pm.worker END`

// MCPServerForOAuth is the address and revision of a server OAuth can sign in
// to: one reached over HTTP with no static headers. Another has no address.
func (s *Store) MCPServerForOAuth(ctx context.Context, id string) (target, revision string, err error) {
	rows, err := s.mcpRows(ctx, " WHERE m.id=?", id)
	if err != nil {
		return "", "", err
	}
	if len(rows) == 0 {
		return "", "", ErrNotFound
	}
	if !rows[0].meta.static() {
		target = rows[0].meta.URL
	}
	return target, rows[0].revision, nil
}
