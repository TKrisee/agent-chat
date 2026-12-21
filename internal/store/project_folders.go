package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Extra project members (§24). The main folder stays projects.folder and is
// reported as member "main"; extra members are separate Git repositories the
// project's agents may change, each delivered with its own local commit.
const projectFoldersMigration = `
CREATE TABLE project_folders (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL,
 name TEXT NOT NULL,
 path TEXT NOT NULL UNIQUE,
 common_dir TEXT NOT NULL,
 position INTEGER NOT NULL,
 PRIMARY KEY(project_id, id),
 UNIQUE(project_id, name)
);
PRAGMA user_version=15;
`

// MainFolderID names the project's original folder among its members.
const MainFolderID = "main"

type ProjectFolder struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	TargetRef string `json:"targetRef,omitempty"`
	// CommonDir is the repository's Git common directory, used to refuse a
	// second path to the same repository. It is not sent to the browser.
	CommonDir string `json:"-"`
}

// ErrFolderBusy refuses a member change while a milestone runs or is held.
var ErrFolderBusy = errors.New("folders can change only while no milestone is running or held")

// FolderConflict names the project that already owns a folder.
type FolderConflict struct {
	ProjectID, ProjectName string
}

func (c *FolderConflict) Error() string {
	return fmt.Sprintf("this folder already belongs to the project %q", c.ProjectName)
}

func loadProjectFolders(ctx context.Context, q querier, project *Project) error {
	rows, err := q.QueryContext(ctx, "SELECT id,name,path,common_dir FROM project_folders WHERE project_id=? ORDER BY position", project.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var extra []ProjectFolder
	for rows.Next() {
		var folder ProjectFolder
		if err := rows.Scan(&folder.ID, &folder.Name, &folder.Path, &folder.CommonDir); err != nil {
			return err
		}
		extra = append(extra, folder)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(extra) == 0 {
		project.Folders = nil
		return nil
	}
	project.Folders = append([]ProjectFolder{{ID: MainFolderID, Name: folderName(project.Folder), Path: project.Folder}}, extra...)
	return nil
}

// ProjectFolders lists every member of a project, the main folder first.
func (s *Store) ProjectFolders(ctx context.Context, principal, projectID string) ([]ProjectFolder, error) {
	project, _, err := lookupProjectChannel(ctx, s.db, principal, projectID)
	if err != nil {
		return nil, err
	}
	return membersOf(project), nil
}

func folderName(path string) string {
	name := filepath.Base(filepath.Clean(path))
	if name == "." || name == string(filepath.Separator) || name == "" {
		return "folder"
	}
	return name
}

func memberBusy(status string) bool { return status == "running" || status == "blocked" }

func folderChangeBusy(ctx context.Context, tx *sql.Tx, project Project) (bool, error) {
	if memberBusy(project.Status) || project.Status == "paused" {
		return true, nil
	}
	var busy bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_states WHERE project_id=? AND (
 COALESCE(json_extract(CAST(state AS TEXT),'$.Done'),0)=0 OR
 EXISTS (SELECT 1 FROM json_each(CAST(state AS TEXT),'$.InFlight') WHERE key IS NOT NULL) OR
 EXISTS (SELECT 1 FROM json_each(CAST(state AS TEXT),'$.Members') WHERE json_extract(value,'$.Attached')=0) OR
 EXISTS (SELECT 1 FROM json_each(CAST(state AS TEXT),'$.ActiveComposites') WHERE key IS NOT NULL) OR
 json_type(CAST(state AS TEXT),'$.MultiDelivery')='object' OR
 json_type(CAST(state AS TEXT),'$.MultiScratch')='object' OR
 COALESCE(json_array_length(CAST(state AS TEXT),'$.CompositeCleanup'),0)>0))`, project.ID).Scan(&busy)
	return busy, err
}

// AddProjectFolder adds an inspected repository root as a project member.
// The caller has verified that path is a canonical repository root and
// that commonDir is its Git common directory; existing members are passed
// with their common directories so aliases and nesting can be refused.
func (s *Store) AddProjectFolder(ctx context.Context, principal, projectID, path, commonDir, mainCommonDir string) (Project, error) {
	return s.addProjectFolder(ctx, principal, projectID, path, commonDir, mainCommonDir, "")
}

func (s *Store) AddIntakeProjectFolder(ctx context.Context, principal, projectID, path, commonDir, mainCommonDir, sourceID string) (Project, error) {
	if sourceID == "" {
		return Project{}, ErrInvalid
	}
	return s.addProjectFolder(ctx, principal, projectID, path, commonDir, mainCommonDir, sourceID)
}

func (s *Store) addProjectFolder(ctx context.Context, principal, projectID, path, commonDir, mainCommonDir, sourceID string) (Project, error) {
	if principal == "" || projectID == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || commonDir == "" {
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
	if sourceID == "" {
		if busy, err := folderChangeBusy(ctx, tx, project); err != nil {
			return Project{}, err
		} else if busy {
			return Project{}, ErrFolderBusy
		}
	} else {
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_origins WHERE project_id=? AND message_id=?)
  AND NOT EXISTS(SELECT 1 FROM project_states WHERE project_id=?)`, projectID, sourceID, projectID).Scan(&allowed); err != nil {
			return Project{}, err
		}
		if !allowed {
			return Project{}, ErrFolderBusy
		}
	}
	var ownerID, ownerName string
	err = tx.QueryRowContext(ctx, `SELECT p.id,p.name FROM projects p WHERE p.folder=?
 UNION SELECT p.id,p.name FROM project_folders f JOIN projects p ON p.id=f.project_id WHERE f.path=? LIMIT 1`, path, path).Scan(&ownerID, &ownerName)
	if err == nil {
		if ownerID == projectID {
			return Project{}, fmt.Errorf("%w: this folder is already in the project", ErrInvalid)
		}
		return Project{}, &FolderConflict{ProjectID: ownerID, ProjectName: ownerName}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Project{}, err
	}
	members := membersOf(project)
	for i, member := range members {
		common := member.CommonDir
		if i == 0 {
			common = mainCommonDir
		}
		if common != "" && common == commonDir {
			return Project{}, fmt.Errorf("%w: %s is the same repository as %s", ErrInvalid, path, member.Path)
		}
		if within(path, member.Path) || within(member.Path, path) {
			return Project{}, fmt.Errorf("%w: %s and %s are nested; add separate repositories only", ErrInvalid, path, member.Path)
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT p.id,p.name FROM projects p LEFT JOIN project_states st ON st.project_id=p.id
 WHERE p.id<>? AND json_extract(CAST(st.state AS TEXT),'$.Repository.CommonDir')=?
 UNION SELECT p.id,p.name FROM project_folders f JOIN projects p ON p.id=f.project_id WHERE f.common_dir=? LIMIT 1`,
		projectID, commonDir, commonDir).Scan(&ownerID, &ownerName)
	if err == nil {
		return Project{}, &FolderConflict{ProjectID: ownerID, ProjectName: ownerName}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Project{}, err
	}
	name := folderName(path)
	for n := 2; ; n++ {
		taken := false
		for _, member := range members {
			taken = taken || strings.EqualFold(member.Name, name)
		}
		if !taken {
			break
		}
		name = fmt.Sprintf("%s-%d", folderName(path), n)
	}
	id := "f-" + strings.ToLower(rand.Text()[:10])
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_folders(project_id,id,name,path,common_dir,position)
 VALUES(?,?,?,?,?,(SELECT COALESCE(MAX(position),0)+1 FROM project_folders WHERE project_id=?))`, projectID, id, name, path, commonDir, projectID); err != nil {
		return Project{}, err
	}
	return s.finishFolderChange(ctx, tx, principal, projectID, channel.ID)
}

// RemoveProjectFolder removes an extra member. Its commits stay in its repo.
func (s *Store) RemoveProjectFolder(ctx context.Context, principal, projectID, folderID string) (Project, error) {
	if folderID == MainFolderID {
		return Project{}, fmt.Errorf("%w: the main folder cannot be removed", ErrInvalid)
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
	if busy, err := folderChangeBusy(ctx, tx, project); err != nil {
		return Project{}, err
	} else if busy {
		return Project{}, ErrFolderBusy
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM project_folders WHERE project_id=? AND id=?", projectID, folderID)
	if err != nil {
		return Project{}, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return Project{}, ErrNotFound
	}
	return s.finishFolderChange(ctx, tx, principal, projectID, channel.ID)
}

func (s *Store) finishFolderChange(ctx context.Context, tx *sql.Tx, principal, projectID, channelID string) (Project, error) {
	project, _, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return Project{}, err
	}
	if err := addEvent(ctx, tx, channelID, principal, "project.updated", project); err != nil {
		return Project{}, err
	}
	return project, s.commitEvents(tx)
}

// membersOf lists a loaded project's members, main folder first.
func membersOf(project Project) []ProjectFolder {
	if len(project.Folders) > 0 {
		return project.Folders
	}
	return []ProjectFolder{{ID: MainFolderID, Name: folderName(project.Folder), Path: project.Folder}}
}

func within(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
