package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type ProviderReservesPatch struct {
	Codex  *int `json:"codex"`
	Claude *int `json:"claude"`
}

// UnmarshalJSON accepts the pre-provider preference only when reading stored
// Settings. The HTTP patch type requires the per-provider object.
func (r *ProviderReserves) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	if len(data) > 0 && data[0] == '{' {
		type reserveObject ProviderReserves
		return json.Unmarshal(data, (*reserveObject)(r))
	}
	var legacy int
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	*r = ProviderReserves{Codex: legacy, Claude: legacy}
	return nil
}

type SettingsPatch struct {
	Chatter              json.RawMessage             `json:"chatter"`
	Port                 json.RawMessage             `json:"port"`
	FreeFloorGB          json.RawMessage             `json:"freeFloorGB"`
	Profile              *string                     `json:"profile"`
	Profiles             map[string]CostProfilePatch `json:"profiles"`
	ProjectsDir          *string                     `json:"projectsDir"`
	SwitchWorkersOnLimit *bool                       `json:"switchWorkersOnLimit"`
	ReservePct           *ProviderReservesPatch      `json:"reservePct"`
	WorkerLimit          *int                        `json:"workerLimit"`
	Notifications        *string                     `json:"notifications"`
	StartOnLogin         *bool                       `json:"startOnLogin"`
	KeepAwake            *bool                       `json:"keepAwake"`
	CheckUpdates         *bool                       `json:"checkUpdates"`
	CacheCapGB           *int                        `json:"cacheCapGB"`
}

func readSettings(ctx context.Context, q querier, principal string) (Settings, error) {
	settings := defaultSettings()
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT data FROM operator_settings WHERE principal=?", principal).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return Settings{}, err
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return Settings{}, err
	}
	// Only the HTTP service can report the listener's current port.
	settings.ActivePort, settings.StartPort = 0, 0
	settings.AppVersion, settings.AppCommit = "", ""
	if settings.Port == 0 {
		settings.Port = DefaultPort
	}
	return settings, nil
}

func setPreference[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

func (s *Store) UpdateSettings(ctx context.Context, principal string, patch SettingsPatch) (Settings, error) {
	return s.UpdateSettingsWithCatalog(ctx, principal, patch, nil)
}

func (s *Store) UpdateSettingsWithCatalog(ctx context.Context, principal string, patch SettingsPatch, providers []ProviderStatus) (Settings, error) {
	if principal == "" {
		return Settings{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Settings{}, err
	}
	defer tx.Rollback()
	settings, err := readSettings(ctx, tx, principal)
	if err != nil {
		return Settings{}, err
	}
	if err := mergeCostProfiles(&settings, patch, providers); err != nil {
		return Settings{}, err
	}
	if len(patch.Chatter) != 0 {
		var choice string
		if err := json.Unmarshal(patch.Chatter, &choice); err != nil {
			return Settings{}, ErrInvalid
		}
		switch choice {
		case "chatty", "handoffs", "templated":
			settings.Chatter = choice
		default:
			return Settings{}, ErrInvalid
		}
	}
	if len(patch.Port) != 0 {
		var port int
		if err := json.Unmarshal(patch.Port, &port); err != nil || port < 1024 || port > 65535 {
			return Settings{}, ErrInvalid
		}
		settings.Port = port
	}
	if len(patch.FreeFloorGB) != 0 {
		var floor *int
		if err := json.Unmarshal(patch.FreeFloorGB, &floor); err != nil || (floor != nil && *floor != 10 && *floor != 20 && *floor != 50) {
			return Settings{}, ErrInvalid
		}
		settings.FreeFloorGB = floor
	}
	setPreference(&settings.SwitchWorkersOnLimit, patch.SwitchWorkersOnLimit)
	if patch.ReservePct != nil {
		setPreference(&settings.ReservePct.Codex, patch.ReservePct.Codex)
		setPreference(&settings.ReservePct.Claude, patch.ReservePct.Claude)
	}
	setPreference(&settings.WorkerLimit, patch.WorkerLimit)
	if patch.ProjectsDir != nil {
		path := strings.TrimSpace(*patch.ProjectsDir)
		if strings.HasPrefix(path, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return Settings{}, ErrInvalid
			}
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") || filepath.Clean(path) == string(filepath.Separator) {
			return Settings{}, ErrInvalid
		}
		settings.ProjectsDir = filepath.Clean(path)
	}
	setPreference(&settings.Notifications, patch.Notifications)
	setPreference(&settings.StartOnLogin, patch.StartOnLogin)
	setPreference(&settings.KeepAwake, patch.KeepAwake)
	setPreference(&settings.CheckUpdates, patch.CheckUpdates)
	setPreference(&settings.CacheCapGB, patch.CacheCapGB)
	if settings.ReservePct.Codex < 0 || settings.ReservePct.Codex > 100 || settings.ReservePct.Claude < 0 || settings.ReservePct.Claude > 100 || settings.WorkerLimit < 1 || settings.WorkerLimit > 64 ||
		settings.CacheCapGB < 1 || (settings.Notifications != "mentions_deliveries" && settings.Notifications != "off") {
		return Settings{}, ErrInvalid
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return Settings{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO operator_settings(principal,data) VALUES(?,?) ON CONFLICT(principal) DO UPDATE SET data=excluded.data", principal, data); err != nil {
		return Settings{}, err
	}
	if err := addEvent(ctx, tx, ShopID, principal, "settings.updated", settings); err != nil {
		return Settings{}, err
	}
	return settings, s.commitEvents(tx)
}

func (s *Store) UpdateProjectPreferences(ctx context.Context, principal, projectID string, profile *string, mcp map[string]MCPRoles) (Project, error) {
	return s.UpdateProjectPreferencesWithWorkspace(ctx, principal, projectID, profile, mcp, nil)
}

func (s *Store) UpdateProjectPreferencesWithWorkspace(ctx context.Context, principal, projectID string, profile *string, mcp map[string]MCPRoles, home *bool) (Project, error) {
	return s.UpdateProjectWorkspaceSettings(ctx, principal, projectID, profile, mcp, home, nil)
}

func (s *Store) UpdateProjectWorkspaceSettings(ctx context.Context, principal, projectID string, profile *string, mcp map[string]MCPRoles, home, outside *bool) (Project, error) {
	if (home != nil || outside != nil) && principal != OperatorID {
		return Project{}, ErrInvalid
	}
	if profile == nil && mcp == nil && home == nil && outside == nil {
		return Project{}, ErrInvalid
	}
	if profile != nil && *profile != "" && !validProfileName(*profile) {
		return Project{}, ErrInvalid
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Project{}, err
	}
	defer tx.Rollback()
	project, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return Project{}, err
	}

	if profile != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET cost_profile=? WHERE id=?", *profile, projectID); err != nil {
			return Project{}, err
		}
		project.Profile = *profile
	}
	if mcp != nil {
		if err := writeProjectMCP(ctx, tx, projectID, mcp); err != nil {
			return Project{}, err
		}
		project, _, err = lookupProjectChannel(ctx, tx, principal, projectID)
		if err != nil {
			return Project{}, err
		}
	}
	if home != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET use_home_folder=? WHERE id=?", *home, projectID); err != nil {
			return Project{}, err
		}
		project.UseHomeFolder = *home
		if _, err := tx.ExecContext(ctx, "DELETE FROM home_check_failures WHERE project_id=?", projectID); err != nil {
			return Project{}, err
		}
	}
	if outside != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET checks_outside_sandbox=? WHERE id=?", *outside, projectID); err != nil {
			return Project{}, err
		}
		project.ChecksOutsideSandbox = *outside
	}

	if err := addEvent(ctx, tx, channel.ID, principal, "project.updated", project); err != nil {
		return Project{}, err
	}
	return project, s.commitEvents(tx)
}

func (s *Store) Settings(ctx context.Context, principal string) (Settings, error) {
	return readSettings(ctx, s.db, principal)
}

func defaultProjectsDirectory() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, "Agent Chat Projects")
}
