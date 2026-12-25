package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/store"
)

type answerInput struct {
	MessageID string `json:"messageId"`
	ClientID  string `json:"clientId"`
	Text      string `json:"text"`
	OptionID  string `json:"optionId"`
}

func (s *Server) answer(ctx context.Context, input answerInput) (any, error) {
	return s.queued(ctx)(s.Store.QueueAnswer(ctx, input.MessageID, input.ClientID, input.Text, input.OptionID))
}

type controlInput struct {
	ProjectID string `json:"projectId"`
	ClientID  string `json:"clientId"`
	Action    string `json:"action"`
}

func (s *Server) control(ctx context.Context, input controlInput) (any, error) {
	return s.queued(ctx)(s.Store.QueueControl(ctx, input.ProjectID, input.ClientID, input.Action))
}

// queued wakes the project engine for a sent message, answer or control. It
// is already committed, so a failed wake is left to startup recovery.
func (s *Server) queued(ctx context.Context) func(store.Message, error) (any, error) {
	return func(message store.Message, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		s.wake(ctx, message)
		return map[string]any{"ok": true, "message": message}, nil
	}
}

func (s *Server) wake(ctx context.Context, message store.Message) {
	if s.SubmitProjectInput != nil {
		if err := s.SubmitProjectInput(context.WithoutCancel(ctx), message); err != nil {
			s.Logger.Error("could not wake project engine", "error", err)
		}
	}
}

type idInput struct {
	ID string `json:"id"`
}

func (s *Server) inbox(ctx context.Context, input idInput) (any, error) {
	item, err := s.Store.OpenInbox(ctx, input.ID)
	return map[string]any{"ok": true, "item": item}, err
}

type readInput struct {
	ChannelID string `json:"channelId"`
	Seq       int64  `json:"seq"`
}

func (s *Server) read(ctx context.Context, input readInput) (any, error) {
	channel, err := s.Store.MarkRead(ctx, input.ChannelID, input.Seq)
	return map[string]any{"ok": true, "channel": channel}, err
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	var input store.SettingsPatch
	if !decodeBody(w, r, &input) {
		return
	}
	var providers []store.ProviderStatus
	if len(input.Profiles) > 0 {
		providers = s.RuntimeView(r.Context()).Providers
	}
	settings, err := s.Store.UpdateSettingsWithCatalog(r.Context(), input, func(settings *store.Settings) error {
		return costprofile.Merge(settings, input.Profiles, providers)
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.SettingsChanged != nil && (input.StartOnLogin != nil || input.KeepAwake != nil) {
		if err := s.SettingsChanged(r.Context(), input, settings); err != nil {
			s.Logger.Error("could not apply app preference", "error", err)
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
		Push                 json.RawMessage           `json:"push"`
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
	var push *string
	if len(input.Push) != 0 {
		if err := json.Unmarshal(input.Push, &push); err != nil || push == nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
	}
	project, err := s.Store.UpdateProjectSettings(r.Context(), input.ProjectID, profile, input.MCPServers, input.UseHomeFolder, input.ChecksOutsideSandbox, push)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": project})
}

type projectRuleInput struct {
	ProjectID string `json:"projectId"`
	ID        string `json:"id"`
	Text      string `json:"text"`
}

func (s *Server) projectRule(ctx context.Context, input projectRuleInput) (any, error) {
	message, err := s.Store.SetRule(ctx, input.ProjectID, input.ID, input.Text)
	if err == nil && s.RulesChanged != nil {
		s.RulesChanged(ctx, message.ChannelID, message.Text)
	}
	return map[string]any{"ok": true}, err
}

type messageMenuInput struct {
	MessageID string `json:"messageId"`
	Text      string `json:"text"`
	Emoji     string `json:"emoji"`
	On        *bool  `json:"on"`
}

// messageMenu answers the message menu's edit, delete, react and pin.
func (s *Server) messageMenu(change func(context.Context, messageMenuInput) (store.Message, error)) http.HandlerFunc {
	return jsonRoute(s, func(ctx context.Context, input messageMenuInput) (any, error) {
		message, err := change(ctx, input)
		return map[string]any{"ok": true, "message": message}, err
	})
}

func (s *Server) editMessage(ctx context.Context, input messageMenuInput) (store.Message, error) {
	return s.Store.EditMessage(ctx, input.MessageID, input.Text)
}

func (s *Server) deleteMessage(ctx context.Context, input messageMenuInput) (store.Message, error) {
	return s.Store.DeleteMessage(ctx, input.MessageID)
}

func (s *Server) reactMessage(ctx context.Context, input messageMenuInput) (store.Message, error) {
	if input.On == nil {
		return store.Message{}, store.ErrInvalid
	}
	message, err := s.Store.ReactMessage(ctx, input.MessageID, store.Reaction{Emoji: input.Emoji}, *input.On)
	if err == nil && *input.On && message.Author.Kind != "operator" && s.Reacted != nil {
		s.Reacted(context.WithoutCancel(ctx), message, input.Emoji)
	}
	return message, err
}

func (s *Server) pinMessage(ctx context.Context, input messageMenuInput) (store.Message, error) {
	if input.On == nil {
		return store.Message{}, store.ErrInvalid
	}
	return s.Store.PinMessage(ctx, input.MessageID, *input.On)
}

type unreadInput struct {
	MessageID string `json:"messageId"`
}

func (s *Server) unread(ctx context.Context, input unreadInput) (any, error) {
	channel, err := s.Store.MarkMessageUnread(ctx, input.MessageID)
	return map[string]any{"ok": true, "channel": channel}, err
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	before, limit, ok := page(r, 50)
	if !ok {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	values := r.URL.Query()
	result, err := s.Store.Search(r.Context(), values.Get("q"), values.Get("projectId"), before, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
