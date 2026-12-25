package server

import (
	"context"
	"net/http"

	"github.com/TKrisee/slop-machine/internal/update"
)

// UpdateChecker reports whether a newer release is published.
type UpdateChecker interface {
	Status(context.Context) update.Status
	Check(context.Context) update.Status
}

func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request, check bool) {
	status := s.Updates.Status(r.Context())
	if check {
		status = s.Updates.Check(r.Context())
	}
	if status.Current == "" {
		status.Current, _ = AppVersion()
	}
	writeJSON(w, http.StatusOK, status)
}
