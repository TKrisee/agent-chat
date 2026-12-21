package server

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

// SetFolderInspector supplies the repository check for project members: it
// returns the canonical repository root and its Git common directory.
func (s *Server) SetFolderInspector(inspect func(context.Context, string) (string, string, error)) {
	s.mu.Lock()
	s.inspectFolder = inspect
	s.mu.Unlock()
}

func (s *Server) projectFolders(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string `json:"projectId"`
		Path      string `json:"path"`
		FolderID  string `json:"folderId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	var project store.Project
	var err error
	if strings.HasSuffix(r.URL.Path, "/remove") {
		project, err = s.store.RemoveProjectFolder(r.Context(), store.OperatorID, input.ProjectID, input.FolderID)
	} else {
		project, err = s.addProjectFolder(r.Context(), input.ProjectID, strings.TrimSpace(input.Path))
	}
	var conflict *store.FolderConflict
	switch {
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, "This folder already belongs to the project "+conflict.ProjectName+". One repository, one project.")
	case errors.Is(err, store.ErrFolderBusy):
		writeError(w, http.StatusConflict, "Folders can change only while no milestone is running or held.")
	case errors.Is(err, errNoInspector):
		writeError(w, http.StatusServiceUnavailable, "Folders can be added once agent runs are available.")
	case errors.Is(err, errNotRepository):
		writeError(w, http.StatusBadRequest, "Choose the top folder of a Git repository.")
	case errors.Is(err, store.ErrInvalid) && strings.Contains(err.Error(), ": "):
		_, detail, _ := strings.Cut(err.Error(), ": ")
		writeError(w, http.StatusBadRequest, strings.ToUpper(detail[:1])+detail[1:]+".")
	case err != nil:
		s.writeStoreError(w, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": project})
	}
}

var (
	errNoInspector   = errors.New("folder inspection is unavailable")
	errNotRepository = errors.New("not a repository root")
)

func (s *Server) addProjectFolder(ctx context.Context, projectID, path string) (store.Project, error) {
	s.mu.Lock()
	inspect := s.inspectFolder
	s.mu.Unlock()
	if inspect == nil {
		return store.Project{}, errNoInspector
	}
	if !filepath.IsAbs(path) {
		return store.Project{}, store.ErrInvalid
	}
	members, err := s.store.ProjectFolders(ctx, store.OperatorID, projectID)
	if err != nil {
		return store.Project{}, err
	}
	root, common, err := inspect(ctx, path)
	if err != nil || root == "" || common == "" {
		return store.Project{}, errNotRepository
	}
	_, mainCommon, err := inspect(ctx, members[0].Path)
	if err != nil {
		mainCommon = ""
	}
	return s.store.AddProjectFolder(ctx, store.OperatorID, projectID, root, common, mainCommon)
}
