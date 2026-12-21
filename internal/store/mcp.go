package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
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
	SignedIn   *bool    `json:"signedIn,omitempty"`
	Command    string   `json:"command,omitempty"`
	Args       []string `json:"args,omitempty"`
	URL        string   `json:"url,omitempty"`
	EnvKeys    []string `json:"envKeys,omitempty"`
	HeaderKeys []string `json:"headerKeys,omitempty"`
}

type mcpRecord struct {
	Command string
	Args    []string
	URL     string
	Env     map[string]string
	Headers map[string]string
}

// MCPRuntimeServer is a private handoff to the app-owned MCP runtime.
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

var ErrMCPCredentialsHTTPS = errors.New("static MCP headers require HTTPS outside loopback")

var ErrMCPCredentialsLocation = errors.New("put MCP credentials in env or headers")

func mcpCredentialArgument(arg string) bool {
	arg = strings.ToLower(strings.TrimSpace(arg))
	flag, _, _ := strings.Cut(arg, "=")
	fields := strings.Fields(flag)
	if len(fields) > 0 {
		switch fields[0] {
		case "--token", "--access-token", "--auth-token", "--api-key", "--apikey", "--password", "--client-secret", "--authorization":
			return true
		}
	}
	for _, option := range []string{"--header=", "--header ", "-h=", "-h"} {
		if strings.HasPrefix(arg, option) {
			arg = strings.TrimSpace(strings.TrimPrefix(arg, option))
			break
		}
	}
	for _, prefix := range []string{"authorization:", "proxy-authorization:", "x-api-key:"} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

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

func (edit MCPEdit) destinationChanged(old mcpRecord) bool {
	return old.Command != edit.Command || old.URL != edit.URL || !slices.Equal(old.Args, edit.Args)
}

func (edit MCPEdit) merge(old mcpRecord) (mcpRecord, error) {
	changed := edit.destinationChanged(old)
	next := mcpRecord{Command: edit.Command, Args: edit.Args, URL: edit.URL}
	var err error
	if edit.Command != "" {
		next.Env, err = mcpSecrets(old.Env, edit.Env, mcpEnv, changed, false)
	} else {
		next.Headers, err = mcpSecrets(old.Headers, edit.Headers, mcpHeader, changed, true)
		if err == nil && len(next.Headers) != 0 {
			endpoint, _ := url.Parse(next.URL) // Checked by MCPEdit.valid.
			if endpoint.Scheme == "http" {
				ip, _ := netip.ParseAddr(endpoint.Hostname())
				if !ip.IsLoopback() {
					return mcpRecord{}, ErrMCPCredentialsHTTPS
				}
			}
		}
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

func listMCPServers(ctx context.Context, q querier) ([]MCPDescriptor, error) {
	rows, err := q.QueryContext(ctx, "SELECT m.id,m.name,m.data,coalesce(o.required,0),o.data IS NOT NULL FROM mcp_servers m LEFT JOIN mcp_oauth o ON o.server_id=m.id AND o.target=json_extract(m.data,'$.URL') ORDER BY m.name,m.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	servers := []MCPDescriptor{}
	for rows.Next() {
		var row MCPDescriptor
		var data []byte
		var oauth, signedIn bool
		if err := rows.Scan(&row.ID, &row.Name, &data, &oauth, &signedIn); err != nil {
			return nil, err
		}
		var record mcpRecord
		if json.Unmarshal(data, &record) != nil {
			return nil, ErrInvalid
		}
		row.Command, row.Args, row.URL = record.Command, record.Args, record.URL
		row.Transport = "stdio"
		if record.URL != "" {
			row.Transport = "http"
		}
		row.EnvKeys, row.HeaderKeys = mcpKeys(record.Env), mcpKeys(record.Headers)
		row.Auth = "none"
		if len(row.EnvKeys) != 0 || len(row.HeaderKeys) != 0 {
			row.Auth = "static"
		}
		if oauth && row.Auth == "none" && record.URL != "" {
			row.Auth, row.SignedIn = "oauth", &signedIn
		}
		servers = append(servers, row)
	}
	return servers, rows.Err()
}

func (s *Store) MCPServers(ctx context.Context) ([]MCPDescriptor, error) {
	return listMCPServers(ctx, s.db)
}

// SaveMCPServers atomically imports new definitions, or edits exactly one
// existing server by its stable ID.
func (s *Store) SaveMCPServers(ctx context.Context, id string, edits map[string]MCPEdit) ([]MCPDescriptor, error) {
	if len(edits) == 0 || len(edits) > 64 || (id != "" && len(edits) != 1) {
		return nil, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var targetChanged bool
	for name, edit := range edits {
		if !mcpName.MatchString(name) || !edit.valid() {
			return nil, ErrInvalid
		}
		for _, arg := range edit.Args {
			if mcpCredentialArgument(arg) {
				return nil, ErrMCPCredentialsLocation
			}
		}
		var old mcpRecord
		if id != "" {
			var data []byte
			if err := tx.QueryRowContext(ctx, "SELECT data FROM mcp_servers WHERE id=?", id).Scan(&data); err != nil {
				return nil, recordError(err)
			}
			if json.Unmarshal(data, &old) != nil {
				return nil, ErrInvalid
			}
		}
		var duplicate int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM mcp_servers WHERE name=? COLLATE NOCASE AND id<>?", name, id).Scan(&duplicate); err != nil {
			return nil, err
		}
		if duplicate != 0 {
			return nil, ErrInvalid
		}
		targetChanged = id != "" && edit.destinationChanged(old)
		updated, err := edit.merge(old)
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(updated)
		if err != nil {
			return nil, err
		}
		revision := "mcp-" + rand.Text()
		if id == "" {
			_, err = tx.ExecContext(ctx, "INSERT INTO mcp_servers(id,name,data,revision) VALUES(?,?,?,?)", revision, name, data, revision)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE mcp_servers SET name=?,data=?,revision=? WHERE id=?", name, data, revision, id)
		}
		if err != nil {
			return nil, err
		}
		if id != "" && (targetChanged || len(updated.Headers) != 0) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth WHERE server_id=?", id); err != nil {
				return nil, err
			}
		}
	}
	// A grant approves the specific target, not a mutable registry row.
	if targetChanged {
		if err := revokeMCPGrants(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	servers, err := listMCPServers(ctx, tx)
	if err != nil {
		return nil, err
	}
	return servers, s.commitEvents(tx)
}

func (s *Store) RemoveMCPServer(ctx context.Context, id string) error {
	if id == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := revokeMCPGrants(ctx, tx, id); err != nil {
		return err
	}
	deleted, err := tx.ExecContext(ctx, "DELETE FROM mcp_servers WHERE id=?", id)
	if err != nil {
		return err
	}
	count, err := deleted.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return s.commitEvents(tx)
}

func revokeMCPGrants(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, "SELECT p.id,p.owner_id FROM project_mcp pm JOIN projects p ON p.id=pm.project_id WHERE pm.server_id=? ORDER BY p.id", id)
	if err != nil {
		return err
	}
	type grant struct{ project, owner string }
	var projects []grant
	for rows.Next() {
		var project grant
		if err := rows.Scan(&project.project, &project.owner); err != nil {
			rows.Close()
			return err
		}
		projects = append(projects, project)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_mcp WHERE server_id=?", id); err != nil {
		return err
	}
	for _, row := range projects {
		project, channel, err := lookupProjectChannel(ctx, tx, row.owner, row.project)
		if err != nil {
			return err
		}
		if err := addEvent(ctx, tx, channel.ID, row.owner, "project.updated", project); err != nil {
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

// MCPConfig returns only the named project's role-enabled definitions. The
// generation changes when one of those definitions or its switch changes.
func (s *Store) MCPConfig(ctx context.Context, principal, projectID, role string) (map[string]MCPRuntimeServer, string, error) {
	if role != "lead" && role != "worker" {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.id,m.name,m.data,m.revision,
 CASE WHEN o.data IS NOT NULL THEN ':signed' ELSE '' END
 FROM mcp_servers m
 LEFT JOIN mcp_oauth o ON o.server_id=m.id AND o.target=json_extract(m.data,'$.URL')
 JOIN project_mcp pm ON pm.server_id=m.id JOIN projects p ON p.id=pm.project_id
 WHERE p.id=? AND p.owner_id=? AND CASE WHEN ?='lead' THEN pm.lead ELSE pm.worker END ORDER BY m.id`, projectID, principal, role)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	servers := map[string]MCPRuntimeServer{}
	var revisions []string
	for rows.Next() {
		var id, name, revision, authGeneration string
		var data []byte
		if err := rows.Scan(&id, &name, &data, &revision, &authGeneration); err != nil {
			return nil, "", err
		}
		var record mcpRecord
		if json.Unmarshal(data, &record) != nil {
			return nil, "", ErrInvalid
		}
		servers[name] = MCPRuntimeServer{ID: id, Command: record.Command, Args: record.Args, URL: record.URL, Env: record.Env, Headers: record.Headers}
		revisions = append(revisions, revision+authGeneration)
	}
	return servers, strings.Join(revisions, ","), rows.Err()
}

// MCPServerForOAuth provides an exact registry revision for the browser sign-in.
func (s *Store) MCPServerForOAuth(ctx context.Context, id string) (MCPRuntimeServer, string, error) {
	var data []byte
	var revision string
	if err := s.db.QueryRowContext(ctx, "SELECT data,revision FROM mcp_servers WHERE id=?", id).Scan(&data, &revision); err != nil {
		return MCPRuntimeServer{}, "", recordError(err)
	}
	var record mcpRecord
	if json.Unmarshal(data, &record) != nil {
		return MCPRuntimeServer{}, "", ErrInvalid
	}
	return MCPRuntimeServer{ID: id, URL: record.URL, Headers: record.Headers}, revision, nil
}
