package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/platform"
)

// MainFolderID names the project's original folder among its members.
const MainFolderID = "main"

type ProjectFolder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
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

// FolderRefusal is an invalid folder change; Reason says why to the operator.
type FolderRefusal struct{ Reason string }

func (r *FolderRefusal) Error() string { return ErrInvalid.Error() + ": " + r.Reason }

func (r *FolderRefusal) Unwrap() error { return ErrInvalid }

func loadProjectFolders(ctx context.Context, q querier, project *Project) error {
	added, err := queryAll(ctx, q, func(row scanner) (ProjectFolder, error) {
		var folder ProjectFolder
		err := row.Scan(&folder.ID, &folder.Name, &folder.Path, &folder.CommonDir)
		return folder, err
	}, "SELECT id,name,path,common_dir FROM project_folders WHERE project_id=? ORDER BY position", project.ID)
	project.Folders = append([]ProjectFolder{{ID: MainFolderID, Name: folderName(project.Folder), Path: project.Folder}}, added...)
	return err
}

// ProjectFolders lists every member of a project, the main folder first.
func (s *Store) ProjectFolders(ctx context.Context, projectID string) ([]ProjectFolder, error) {
	project, _, err := lookupProjectChannel(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	return project.Folders, nil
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
 json_type(CAST(state AS TEXT),'$.Delivery')='object'))`, project.ID).Scan(&busy)
	return busy, err
}

// AddProjectFolder adds an inspected repository root as a project member,
// refused while the project is busy. The caller has verified that path is a
// canonical repository root and that commonDir is its Git common directory;
// mainCommonDir is the main folder's, so aliases of it can be refused.
func (s *Store) AddProjectFolder(ctx context.Context, projectID, path, commonDir, mainCommonDir string) (Project, error) {
	if projectID == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || commonDir == "" {
		return Project{}, ErrInvalid
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Project, error) {
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
		if err != nil {
			return Project{}, err
		}
		if busy, err := folderChangeBusy(ctx, tx, project); err != nil {
			return Project{}, err
		} else if busy {
			return Project{}, ErrFolderBusy
		}
		if _, err := insertProjectFolder(ctx, tx, project, path, commonDir, mainCommonDir); err != nil {
			return Project{}, err
		}
		return s.finishFolderChange(ctx, tx, projectID, channel.ID)
	})
}

// insertProjectFolder adds the folder under a free name, unless it belongs to
// a project already or overlaps one of this project's folders.
func insertProjectFolder(ctx context.Context, tx *sql.Tx, project Project, path, commonDir, mainCommonDir string) (Project, error) {
	var ownerID, ownerName string
	err := tx.QueryRowContext(ctx, `SELECT p.id,p.name FROM projects p WHERE p.folder=?
 UNION SELECT p.id,p.name FROM project_folders f JOIN projects p ON p.id=f.project_id WHERE f.path=? LIMIT 1`, path, path).Scan(&ownerID, &ownerName)
	if err == nil {
		if ownerID == project.ID {
			return Project{}, &FolderRefusal{"this folder is already in the project"}
		}
		return Project{}, &FolderConflict{ProjectID: ownerID, ProjectName: ownerName}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Project{}, err
	}
	for i, member := range project.Folders {
		common := member.CommonDir
		if i == 0 {
			common = mainCommonDir
		}
		if common != "" && common == commonDir {
			return Project{}, &FolderRefusal{path + " is the same repository as " + member.Path}
		}
		if path != member.Path && (platform.Inside(member.Path, path) || platform.Inside(path, member.Path)) {
			return Project{}, &FolderRefusal{path + " and " + member.Path + " are nested; add separate repositories only"}
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT p.id,p.name FROM projects p LEFT JOIN project_states st ON st.project_id=p.id
 WHERE p.id<>? AND json_extract(CAST(st.state AS TEXT),'$.Repository.CommonDir')=?
 UNION SELECT p.id,p.name FROM project_folders f JOIN projects p ON p.id=f.project_id WHERE f.common_dir=? LIMIT 1`,
		project.ID, commonDir, commonDir).Scan(&ownerID, &ownerName)
	if err == nil {
		return Project{}, &FolderConflict{ProjectID: ownerID, ProjectName: ownerName}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Project{}, err
	}
	name := folderName(path)
	for n := 2; ; n++ {
		taken := false
		for _, member := range project.Folders {
			taken = taken || strings.EqualFold(member.Name, name)
		}
		if !taken {
			break
		}
		name = fmt.Sprintf("%s-%d", folderName(path), n)
	}
	id := "f-" + strings.ToLower(rand.Text()[:10])
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_folders(project_id,id,name,path,common_dir,position)
 VALUES(?,?,?,?,?,(SELECT COALESCE(MAX(position),0)+1 FROM project_folders WHERE project_id=?))`, project.ID, id, name, path, commonDir, project.ID); err != nil {
		return Project{}, err
	}
	project, _, err = lookupProjectChannel(ctx, tx, project.ID)
	return project, err
}

// RemoveProjectFolder removes an extra member. Its commits stay in its repo.
func (s *Store) RemoveProjectFolder(ctx context.Context, projectID, folderID string) (Project, error) {
	if folderID == MainFolderID {
		return Project{}, &FolderRefusal{"the main folder cannot be removed"}
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Project, error) {
		project, channel, err := lookupProjectChannel(ctx, tx, projectID)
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
		return s.finishFolderChange(ctx, tx, projectID, channel.ID)
	})
}

func (s *Store) finishFolderChange(ctx context.Context, tx *sql.Tx, projectID, channelID string) (Project, error) {
	project, _, err := lookupProjectChannel(ctx, tx, projectID)
	if err != nil {
		return Project{}, err
	}
	return project, addEvent(ctx, tx, channelID, "project.updated", project)
}
