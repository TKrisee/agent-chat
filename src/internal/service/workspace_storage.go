package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

type WorkspaceChangedFile struct {
	Path string `json:"path"`
	Size int64  `json:"size_bytes"`
}
type WorkspaceStorage struct {
	Workspace string                 `json:"workspace"`
	Baseline  int64                  `json:"baseline_bytes"`
	Total     int64                  `json:"total_bytes"`
	Changed   []WorkspaceChangedFile `json:"changed"`
	Limited   bool                   `json:"limited"`
	Complete  bool                   `json:"complete"`
}
type workspaceFile struct{ size, modified int64 }
type workspaceSample struct {
	total int64
	files map[string]workspaceFile
}

// Logical sizes are observations; symlinks are not traversed or charged.
func sampleWorkspace(ctx context.Context, root string) (workspaceSample, error) {
	sample := workspaceSample{files: map[string]workspaceFile{}}
	initial, err := os.Lstat(root)
	if err != nil {
		return sample, err
	}
	if !initial.IsDir() || initial.Mode()&os.ModeSymlink != 0 {
		return sample, errors.New("workspace is not a directory")
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		return sample, err
	}
	defer opened.Close()
	dir, err := opened.Open(".")
	if err != nil {
		return sample, err
	}
	actual, err := dir.Stat()
	dir.Close()
	if err != nil {
		return sample, err
	}
	if !os.SameFile(initial, actual) {
		return sample, errors.New("workspace identity changed")
	}
	err = fs.WalkDir(opened.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return errors.New("workspace is not a directory")
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, e := entry.Info()
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if len(sample.files) >= 200000 {
			return errors.New("workspace scan entry limit exceeded")
		}
		sample.files[filepath.ToSlash(path)] = workspaceFile{info.Size(), info.ModTime().UnixNano()}
		sample.total += info.Size()
		return nil
	})
	return sample, err
}
func workspaceReport(before, after workspaceSample, limited, complete bool) WorkspaceStorage {
	r := WorkspaceStorage{Baseline: before.total, Total: after.total, Changed: []WorkspaceChangedFile{}, Limited: limited, Complete: complete}
	for path, f := range after.files {
		if old, ok := before.files[path]; !ok || old != f {
			r.Changed = append(r.Changed, WorkspaceChangedFile{path, f.size})
		}
	}
	sort.Slice(r.Changed, func(i, j int) bool {
		if r.Changed[i].Size == r.Changed[j].Size {
			return r.Changed[i].Path < r.Changed[j].Path
		}
		return r.Changed[i].Size > r.Changed[j].Size
	})
	if len(r.Changed) > 20 {
		r.Changed = r.Changed[:20]
	}
	return r
}
func (s *Service) saveWorkspaceReport(id, workspace string, r WorkspaceStorage) error {
	b, err := json.Marshal(r.Changed)
	if err != nil {
		return err
	}
	return s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO workspace_storage_reports(job_id,workspace_path,baseline_bytes,total_bytes,changed_json,limited,complete) VALUES(?,?,?,?,?,?,?) ON CONFLICT(job_id) DO UPDATE SET workspace_path=excluded.workspace_path,baseline_bytes=excluded.baseline_bytes,total_bytes=excluded.total_bytes,changed_json=excluded.changed_json,limited=excluded.limited,complete=excluded.complete`, id, workspace, r.Baseline, r.Total, string(b), r.Limited, r.Complete)
		return err
	})
}
func (s *Service) workspaceBudget(project string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE((SELECT limit_mib FROM workspace_budgets WHERE project_id=?),0)`, project).Scan(&n)
	return n * 1024 * 1024, err
}
func (s *Service) setWorkspaceBudget(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 1 || len(r.PostForm["limit_mib"]) != 1 {
		httpFailure(w, fmt.Errorf("%w: one limit_mib is required", errInvalid))
		return
	}
	value := r.PostForm.Get("limit_mib")
	var n int64
	var err error
	if value != "" {
		n, err = strconv.ParseInt(value, 10, 32)
	}
	if err != nil || n < 0 || n > 1048576 {
		httpFailure(w, fmt.Errorf("%w: invalid workspace budget", errInvalid))
		return
	}
	err = s.write(func(tx *sql.Tx) error {
		var exists int
		if e := tx.QueryRow(`SELECT count(*) FROM projects WHERE id=?`, r.PathValue("id")).Scan(&exists); e != nil {
			return e
		}
		if exists == 0 {
			return errAbsent
		}
		if n == 0 {
			_, e := tx.Exec(`DELETE FROM workspace_budgets WHERE project_id=?`, r.PathValue("id"))
			return e
		}
		_, e := tx.Exec(`INSERT INTO workspace_budgets(project_id,limit_mib) VALUES(?,?) ON CONFLICT(project_id) DO UPDATE SET limit_mib=excluded.limit_mib`, r.PathValue("id"), n)
		return e
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const workspaceSampleInterval = 10 * time.Second
