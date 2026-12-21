package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/TKrisee/agent-chat/internal/store"
)

type LaunchController interface {
	Launch(context.Context, store.LaunchTarget) (store.LaunchResult, error)
	Stop(context.Context, store.LaunchTarget) (store.LaunchResult, error)
	Status(projectID string) store.LaunchResult
}

// LegacyLaunchController checks the one legacy static entry point against the
// verified delivery. No generic file discovery is performed by the server.
type LegacyLaunchController interface {
	CanLaunchLegacy(context.Context, store.LaunchTarget) bool
}

func (s *Server) SetLaunchController(controller LaunchController) { s.launchController = controller }

func (s *Server) applyLaunch(ctx context.Context, project *store.Project) {
	project.Launch = nil
	target, err := s.store.ProjectLaunchTarget(ctx, store.OperatorID, project.ID)
	if err != nil {
		return
	}
	if target.Spec != nil {
		label := "Open project"
		if target.Spec.Kind == "run" {
			label = "Run project"
		}
		project.Launch = &store.LaunchPreview{Kind: target.Spec.Kind, Label: label, Folder: target.Spec.Folder, MergedCheckSkipped: target.MergedCheckSkipped}
	} else if supports, ok := s.launchController.(LegacyLaunchController); ok && supports.CanLaunchLegacy(ctx, target) {
		project.Launch = &store.LaunchPreview{Kind: "open", Label: "Open project"}
	}
	if project.Launch != nil && s.launchController != nil {
		state := s.launchController.Status(project.ID)
		project.Launch.Running, project.Launch.URL = state.Running, state.URL
	}
}

func (s *Server) launch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string `json:"projectId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	if s.launchController == nil {
		s.writeStoreError(w, store.ErrUnsupported)
		return
	}
	target, err := s.store.ProjectLaunchTarget(r.Context(), store.OperatorID, input.ProjectID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	stop := r.URL.Path == "/api/launch/stop"
	var state store.LaunchResult
	if stop {
		state, err = s.launchController.Stop(r.Context(), target)
	} else {
		if target.Spec == nil {
			supports, ok := s.launchController.(LegacyLaunchController)
			if !ok || !supports.CanLaunchLegacy(r.Context(), target) {
				s.writeStoreError(w, store.ErrNotFound)
				return
			}
		}
		state, err = s.launchController.Launch(r.Context(), target)
	}
	if err != nil {
		if errors.Is(err, store.ErrUnsupported) || errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrNotFound) {
			s.writeStoreError(w, err)
		} else {
			s.logger.Error("project launch operation failed", "error", err)
			writeError(w, http.StatusConflict, "Could not open or run the delivered project.")
		}
		return
	}
	if err := s.store.NotifyProjectLaunch(context.WithoutCancel(r.Context()), store.OperatorID, input.ProjectID); err != nil {
		s.logger.Error("could not update project launch status", "error", err)
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		store.LaunchResult
	}{true, state})
}
