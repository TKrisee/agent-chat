package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/TKrisee/slop-machine/internal/store"
)

type LaunchController interface {
	Launch(context.Context, store.LaunchTarget) (store.LaunchResult, error)
	Stop(context.Context, store.LaunchTarget) (store.LaunchResult, error)
	Status(projectID string) store.LaunchResult
}

// applyLive adds what the running program knows about a project.
func (s *Server) applyLive(ctx context.Context, project *store.Project) {
	if s.FolderBehind != nil {
		project.FolderBehind = s.FolderBehind(project.ID)
	}
	target, err := s.Store.ProjectLaunchTarget(ctx, project.ID)
	if err != nil {
		return
	}
	state := s.Launches.Status(project.ID)
	project.Launch = target.Preview()
	project.Launch.Running, project.Launch.URL = state.Running, state.URL
}

func (s *Server) launch(w http.ResponseWriter, r *http.Request) {
	s.projectLaunchMu.Lock()
	defer s.projectLaunchMu.Unlock()

	var input struct {
		ProjectID string `json:"projectId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	target, err := s.Store.ProjectLaunchTarget(r.Context(), input.ProjectID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	stop := r.URL.Path == "/api/launch/stop"
	if !stop {
		pending, err := s.Store.ProjectRemovalPending(r.Context(), input.ProjectID)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if pending {
			writeError(w, http.StatusConflict, "This project is queued for removal.")
			return
		}
	}
	var state store.LaunchResult
	if stop {
		state, err = s.Launches.Stop(r.Context(), target)
	} else {
		state, err = s.Launches.Launch(r.Context(), target)
	}
	if err != nil {
		if errors.Is(err, store.ErrUnsupported) || errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrNotFound) {
			s.writeStoreError(w, err)
		} else {
			s.Logger.Error("project launch operation failed", "error", err)
			writeError(w, http.StatusConflict, "Could not open or run the delivered project.")
		}
		return
	}
	if err := s.Store.NotifyProject(context.WithoutCancel(r.Context()), input.ProjectID); err != nil {
		s.Logger.Error("could not update project launch status", "error", err)
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		store.LaunchResult
	}{true, state})
}
