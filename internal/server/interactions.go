package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/TKrisee/agent-chat/internal/store"
)

func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	var input struct {
		MessageID string `json:"messageId"`
		ClientID  string `json:"clientId"`
		Text      string `json:"text"`
		OptionID  string `json:"optionId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	message, err := s.store.QueueAnswer(r.Context(), store.OperatorID, input.MessageID, input.ClientID, input.Text, input.OptionID)
	s.queuedAction(w, r, message, err)
}

func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string `json:"projectId"`
		ClientID  string `json:"clientId"`
		Action    string `json:"action"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	message, err := s.store.QueueControl(r.Context(), store.OperatorID, input.ProjectID, input.ClientID, input.Action)
	s.queuedAction(w, r, message, err)
}

func (s *Server) queuedAction(w http.ResponseWriter, r *http.Request, message store.Message, err error) {
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.submitProjectInput != nil {
		if err := s.submitProjectInput(context.WithoutCancel(r.Context()), message); err != nil {
			s.logger.Error("could not wake project engine", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message})
}

func (s *Server) inbox(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	item, err := s.store.OpenInbox(r.Context(), store.OperatorID, input.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": item})
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	var input store.SettingsPatch
	if !decodeBody(w, r, &input) {
		return
	}
	var providers []store.ProviderStatus
	if len(input.Profiles) > 0 && s.runtimeView != nil {
		providers = s.runtimeView(r.Context()).Providers
	}
	settings, err := s.store.UpdateSettingsWithCatalog(r.Context(), store.OperatorID, input, providers)
	if errors.Is(err, store.ErrProfileLeadRemoved) {
		writeError(w, http.StatusBadRequest, "Switch the Lead model before removing it from the profile.")
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.settingsChanged != nil && (input.StartOnLogin != nil || input.KeepAwake != nil) {
		if err := s.settingsChanged(r.Context(), input, settings); err != nil {
			s.logger.Error("could not apply app preference", "error", err)
			writeError(w, http.StatusServiceUnavailable, "Preference saved. The system change could not be applied.")
			return
		}
	}
	s.applyRuntime(r.Context(), &settings)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": settings})
}

func (s *Server) projectPreferences(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ChecksOutsideSandbox *bool                     `json:"checksOutsideSandbox"`
		UseHomeFolder        *bool                     `json:"useHomeFolder"`
		ProjectID            string                    `json:"projectId"`
		Profile              json.RawMessage           `json:"profile"`
		MCPServers           map[string]store.MCPRoles `json:"mcpServers"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	var profile *string
	if len(input.Profile) != 0 {
		var selected string
		if !bytes.Equal(bytes.TrimSpace(input.Profile), []byte("null")) {
			if err := json.Unmarshal(input.Profile, &selected); err != nil || selected == "" {
				s.writeStoreError(w, store.ErrInvalid)
				return
			}
		}
		profile = &selected
	}
	project, err := s.store.UpdateProjectWorkspaceSettings(r.Context(), store.OperatorID, input.ProjectID, profile, input.MCPServers, input.UseHomeFolder, input.ChecksOutsideSandbox)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": project})
}

func (s *Server) messageMenu(w http.ResponseWriter, r *http.Request) {
	var input struct {
		MessageID string `json:"messageId"`
		Text      string `json:"text"`
		Emoji     string `json:"emoji"`
		On        *bool  `json:"on"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	var message store.Message
	var err error
	switch r.URL.Path {
	case "/api/edit":
		message, err = s.store.EditMessage(r.Context(), store.OperatorID, input.MessageID, input.Text)
	case "/api/delete":
		message, err = s.store.DeleteMessage(r.Context(), store.OperatorID, input.MessageID)
	case "/api/react", "/api/pin":
		if input.On == nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		if r.URL.Path == "/api/react" {
			message, err = s.store.ReactMessage(r.Context(), store.OperatorID, input.MessageID, input.Emoji, *input.On)
		} else {
			message, err = s.store.PinMessage(r.Context(), store.OperatorID, input.MessageID, *input.On)
		}
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message})
}

func (s *Server) unread(w http.ResponseWriter, r *http.Request) {
	var input struct {
		MessageID string `json:"messageId"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	channel, err := s.store.MarkMessageUnread(r.Context(), store.OperatorID, input.MessageID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": channel})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	before, ok := cursor(values.Get("before"))
	if !ok {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	limit := 50
	if raw := values.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
	}
	page, err := s.store.Search(r.Context(), store.OperatorID, values.Get("q"), values.Get("projectId"), before, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}
