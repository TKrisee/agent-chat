package server

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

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
		project, err = s.Store.RemoveProjectFolder(r.Context(), input.ProjectID, input.FolderID)
	} else {
		project, err = s.addProjectFolder(r.Context(), input.ProjectID, strings.TrimSpace(input.Path))
	}
	var conflict *store.FolderConflict
	var refusal *store.FolderRefusal
	switch {
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, "This folder already belongs to the project "+conflict.ProjectName+". One repository, one project.")
	case errors.Is(err, store.ErrFolderBusy):
		writeError(w, http.StatusConflict, "Folders can change only while no milestone is running or held.")
	case errors.Is(err, errNoInspector):
		writeError(w, http.StatusServiceUnavailable, "Folders can be added once agent runs are available.")
	case errors.Is(err, errNotRepository):
		writeError(w, http.StatusBadRequest, "Choose the top folder of a Git repository.")
	case errors.As(err, &refusal):
		writeError(w, http.StatusBadRequest, strings.ToUpper(refusal.Reason[:1])+refusal.Reason[1:]+".")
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
	inspect := s.InspectFolder
	if inspect == nil {
		return store.Project{}, errNoInspector
	}
	if !filepath.IsAbs(path) {
		return store.Project{}, store.ErrInvalid
	}
	members, err := s.Store.ProjectFolders(ctx, projectID)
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
	return s.Store.AddProjectFolder(ctx, projectID, root, common, mainCommon)
}

// projectFolder brings the finished work into the project's own folder.
func (s *Server) projectFolder(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string   `json:"projectId"`
		Anyway    bool     `json:"anyway"`
		Files     []string `json:"files"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	if s.UpdateFolder == nil {
		writeError(w, http.StatusConflict, "Start Slop Machine with agent runs enabled before updating a project's folder.")
		return
	}
	pending, err := s.Store.ProjectRemovalPending(r.Context(), input.ProjectID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if pending {
		writeError(w, http.StatusConflict, "This project is queued for removal.")
		return
	}
	update, err := s.UpdateFolder(r.Context(), input.ProjectID, input.Anyway, input.Files)
	if errors.Is(err, store.ErrNotFound) {
		s.writeStoreError(w, err)
		return
	}
	if err != nil {
		s.Logger.Error("could not update a project's folder", "error", err)
		writeError(w, http.StatusConflict, "Your folder could not be updated: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		store.FolderUpdate
	}{true, update})
}
