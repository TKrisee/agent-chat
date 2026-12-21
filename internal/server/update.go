package server

import (
	"context"
	"net/http"

	"github.com/TKrisee/agent-chat/internal/update"
)

// UpdateChecker reports whether a newer release is published.
type UpdateChecker interface {
	Status(context.Context) update.Status
	Check(context.Context) update.Status
}

// SetUpdateChecker connects the release check shown under Settings → About.
func (s *Server) SetUpdateChecker(checker UpdateChecker) { s.updates = checker }

func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request, check bool) {
	if s.updates == nil {
		current, _ := AppVersion()
		writeJSON(w, http.StatusOK, update.Status{State: "off", Current: current, Problem: "Update checks are not available in this build."})
		return
	}
	status := s.updates.Status(r.Context())
	if check {
		status = s.updates.Check(r.Context())
	}
	if status.Current == "" {
		status.Current, _ = AppVersion()
	}
	writeJSON(w, http.StatusOK, status)
}
