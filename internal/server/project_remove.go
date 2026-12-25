package server

import (
	"net/http"

	"github.com/TKrisee/slop-machine/internal/store"
)

func (s *Server) projectRemove(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string `json:"projectId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	if input.ProjectID == "" {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	if s.RemoveProject == nil {
		writeError(w, http.StatusConflict, "Start Slop Machine with project actions enabled before removing a project.")
		return
	}
	s.projectLaunchMu.Lock()
	defer s.projectLaunchMu.Unlock()
	if s.Launches.Status(input.ProjectID).Running {
		writeError(w, http.StatusConflict, "Stop the launched project before removing it.")
		return
	}
	if err := s.RemoveProject(r.Context(), input.ProjectID); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
