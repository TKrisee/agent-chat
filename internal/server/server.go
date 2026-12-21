package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

const (
	sessionCookie = "agentchat_session"
	bootstrapTTL  = 2 * time.Minute
)

type Server struct {
	mcpProxy           http.Handler
	mcpOAuth           *MCPOAuth
	startPort          int
	ActivePort         int
	launchController   LaunchController
	store              *store.Store
	host               string
	origin             string
	assets             http.Handler
	logger             *slog.Logger
	submitProjectInput func(context.Context, store.Message) error
	agentProblem       string
	runtimeView        func(context.Context) store.RuntimeView
	skillBridge        SkillBridge
	settingsChanged    func(context.Context, store.SettingsPatch, store.Settings) error
	inspectFolder      func(context.Context, string) (string, string, error)
	updates            UpdateChecker

	mu        sync.Mutex
	bootstrap map[string]time.Time
}

func New(database *store.Store, host string, assets fs.FS, logger *slog.Logger) (*Server, error) {
	_, portText, _ := net.SplitHostPort(host)
	activePort, _ := strconv.Atoi(portText)
	return &Server{
		ActivePort: activePort, startPort: activePort, store: database, host: host, origin: "http://" + host,
		assets: http.FileServer(http.FS(assets)), logger: logger,
		bootstrap: make(map[string]time.Time),
	}, nil
}

// EnableProjectInputs connects the durable chat outbox to the project engine.
// The process calls this once, before serving HTTP.
func (s *Server) EnableProjectInputs(submit func(context.Context, store.Message) error) {
	s.submitProjectInput = submit
}

// SetAgentStartupProblem describes a failed optional agent startup. The
// process sets it before serving HTTP; the chat remains usable.
func (s *Server) SetAgentStartupProblem(message string) {
	s.agentProblem = message
}

// SetRuntimeView installs a read-only snapshot of observed process state before serving.
func (s *Server) SetRuntimeView(view func(context.Context) store.RuntimeView) {
	s.runtimeView = view
}

func (s *Server) SetSettingsChanged(callback func(context.Context, store.SettingsPatch, store.Settings) error) {
	s.settingsChanged = callback
}

// SetStartPort records the preference attempted during binding. Call before
// serving requests. A pending preference save does not alter it.
func (s *Server) SetStartPort(port int) {
	s.startPort = port
}

func (s *Server) applyRuntime(ctx context.Context, settings *store.Settings) []any {
	settings.ActivePort, settings.StartPort = s.ActivePort, s.startPort
	settings.AppVersion, settings.AppCommit = AppVersion()
	usage := []any{}
	if s.runtimeView != nil {
		view := s.runtimeView(ctx)
		if view.Providers != nil {
			settings.Providers = view.Providers
		}
		settings.Storage = view.Storage
		settings.AppRuntime = view.App
		for _, window := range view.Usage {
			usage = append(usage, window)
		}
	}
	settings.Profiles = store.EffectiveProfiles(settings.Profiles, settings.Providers)
	for key, profile := range settings.Profiles {
		profile.DisableCheapModel = false
		settings.Profiles[key] = profile
	}

	return usage
}

func randomToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func (s *Server) LaunchURL() (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var oldestToken string
	var oldestExpiry time.Time
	for pending, expiry := range s.bootstrap {
		if !expiry.After(now) {
			delete(s.bootstrap, pending)
		} else if oldestToken == "" || expiry.Before(oldestExpiry) {
			oldestToken, oldestExpiry = pending, expiry
		}
	}
	if len(s.bootstrap) >= 32 {
		delete(s.bootstrap, oldestToken)
	}
	s.bootstrap[token] = now.Add(bootstrapTTL)
	return s.origin + "/#t=" + token, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if r.URL.Path == mcpProxyPath {
		if r.Host != s.host || (len(r.Header.Values("Origin")) != 0 && !s.originAllowed(r)) {
			writeError(w, http.StatusForbidden, "Request origin is not allowed")
			return
		}
		if s.mcpProxy == nil {
			http.NotFound(w, r)
			return
		}
		s.mcpProxy.ServeHTTP(w, r)
		return
	}
	if r.Host != s.host || !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "Request origin is not allowed")
		return
	}
	if r.URL.Path == "/api/folders" {
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "Open Agent Chat from its launch URL")
			return
		}
		if r.Header.Get("Origin") == "" && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
			writeError(w, http.StatusForbidden, "Request origin is not allowed")
			return
		}
		if allowMethod(w, r, http.MethodGet) {
			s.folders(w, r)
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/skills/") || r.URL.Path == "/api/skills" {
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "Open Agent Chat from its launch URL")
			return
		}
		s.skills(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/attachments/") || r.URL.Path == "/api/attachments" {
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "Open Agent Chat from its launch URL")
			return
		}
		s.attachments(w, r)
		return
	}
	switch r.URL.Path {
	case "/api/mcp/oauth/callback":
		if allowMethod(w, r, http.MethodGet) {
			s.mcpOAuthCallback(w, r)
		}
	case "/api/session":
		if allowMethod(w, r, http.MethodPost) {
			s.startSession(w, r)
		}
	case "/api/snapshot", "/api/events", "/api/messages", "/api/send", "/api/read", "/api/answer", "/api/control", "/api/inbox", "/api/settings", "/api/project", "/api/project/folders", "/api/project/folders/remove", "/api/launch", "/api/launch/stop", "/api/edit", "/api/delete", "/api/react", "/api/pin", "/api/unread", "/api/search", "/api/mcp/servers", "/api/mcp/servers/remove", "/api/mcp/servers/signin", "/api/mcp/servers/signin/status", "/api/mcp/servers/signin/cancel", "/api/update", "/api/update/check":
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "Open Agent Chat from its launch URL")
			return
		}
		switch r.URL.Path {
		case "/api/snapshot":
			if allowMethod(w, r, http.MethodGet) {
				s.snapshot(w, r)
			}
		case "/api/events":
			if allowMethod(w, r, http.MethodGet) {
				s.events(w, r)
			}
		case "/api/messages":
			if allowMethod(w, r, http.MethodGet) {
				s.messages(w, r)
			}
		case "/api/send":
			if allowMethod(w, r, http.MethodPost) {
				s.send(w, r)
			}
		case "/api/answer":
			if allowMethod(w, r, http.MethodPost) {
				s.answer(w, r)
			}
		case "/api/control":
			if allowMethod(w, r, http.MethodPost) {
				s.control(w, r)
			}
		case "/api/edit", "/api/delete", "/api/react", "/api/pin":
			if allowMethod(w, r, http.MethodPost) {
				s.messageMenu(w, r)
			}
		case "/api/unread":
			if allowMethod(w, r, http.MethodPost) {
				s.unread(w, r)
			}
		case "/api/search":
			if allowMethod(w, r, http.MethodGet) {
				s.search(w, r)
			}
		case "/api/launch", "/api/launch/stop":
			if allowMethod(w, r, http.MethodPost) {
				s.launch(w, r)
			}
		case "/api/settings":
			if allowMethod(w, r, http.MethodPost) {
				s.settings(w, r)
			}
		case "/api/update":
			if allowMethod(w, r, http.MethodGet) {
				s.updateStatus(w, r, false)
			}
		case "/api/update/check":
			if allowMethod(w, r, http.MethodPost) {
				s.updateStatus(w, r, true)
			}
		case "/api/mcp/servers":
			s.mcpServers(w, r)
		case "/api/mcp/servers/signin":
			if allowMethod(w, r, http.MethodPost) {
				s.mcpOAuthSignIn(w, r)
			}
		case "/api/mcp/servers/signin/status":
			s.mcpDeviceStatus(w, r)
		case "/api/mcp/servers/signin/cancel":
			s.mcpDeviceCancel(w, r)
		case "/api/mcp/servers/remove":
			if allowMethod(w, r, http.MethodPost) {
				s.removeMCPServer(w, r)
			}
		case "/api/project":
			if allowMethod(w, r, http.MethodPost) {
				s.projectPreferences(w, r)
			}
		case "/api/project/folders", "/api/project/folders/remove":
			if allowMethod(w, r, http.MethodPost) {
				s.projectFolders(w, r)
			}
		case "/api/inbox":
			if allowMethod(w, r, http.MethodPost) {
				s.inbox(w, r)
			}
		case "/api/read":
			if allowMethod(w, r, http.MethodPost) {
				s.read(w, r)
			}
		}
	default:
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" {
			writeError(w, http.StatusNotFound, "Endpoint is not available")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			allowMethod(w, r, http.MethodGet)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:")
		s.assets.ServeHTTP(w, r)
	}
}

func (s *Server) originAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 0 {
		return len(origins) == 1 && origins[0] == s.origin
	}
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "Method is not allowed")
	return false
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request) {
	token, supplied := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	expires, found := s.bootstrap[token]
	accepted := supplied && found && expires.After(time.Now())
	if supplied && found {
		delete(s.bootstrap, token)
	}
	s.mu.Unlock()
	if !accepted {
		writeError(w, http.StatusUnauthorized, "Launch token is not valid or has already been used")
		return
	}
	if !s.authenticated(r) {
		value, err := randomToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not start the browser session")
			return
		}
		if err := s.store.SaveBrowserSession(r.Context(), sha256.Sum256([]byte(value)), time.Now().Add(24*time.Hour)); err != nil {
			s.logger.Error("could not save browser session", "error", err)
			writeError(w, http.StatusInternalServerError, "Could not start the browser session")
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name: sessionCookie, Value: value, Path: "/api", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) authenticated(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || len(cookie.Value) != 64 {
		return false
	}
	if _, err := hex.DecodeString(cookie.Value); err != nil {
		return false
	}
	valid, err := s.store.BrowserSessionMatches(r.Context(), sha256.Sum256([]byte(cookie.Value)), time.Now())
	return err == nil && valid
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.store.Snapshot(r.Context(), store.OperatorID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	snapshot.Usage = s.applyRuntime(r.Context(), &snapshot.Settings)
	for i := range snapshot.Projects {
		s.applyLaunch(r.Context(), &snapshot.Projects[i])
	}
	writeJSON(w, http.StatusOK, struct {
		store.Snapshot
		AgentRuns    bool   `json:"agentRuns"`
		AgentProblem string `json:"agentProblem,omitempty"`
	}{snapshot, s.submitProjectInput != nil, s.agentProblem})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	before, ok := cursor(values.Get("before"))
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid message cursor")
		return
	}
	limit := 200
	if raw := values.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			writeError(w, http.StatusBadRequest, "Message limit must be between 1 and 200")
			return
		}
	}
	messages, err := s.store.FilterMessages(r.Context(), store.OperatorID, values.Get("channel"), values.Get("threadOf"), values.Get("pinned") == "1", before, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages})
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	var input store.SendInput
	if !decodeBody(w, r, &input) {
		return
	}
	message, err := s.store.Send(r.Context(), store.OperatorID, input)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.submitProjectInput != nil {
		if err := s.submitProjectInput(context.WithoutCancel(r.Context()), message); err != nil {
			// A send is already committed. Keep the successful response and let
			// startup recovery see the input even if the wake failed.
			s.logger.Error("could not wake project engine", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message})
}

func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ChannelID string `json:"channelId"`
		Seq       int64  `json:"seq"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	channel, err := s.store.MarkRead(r.Context(), store.OperatorID, input.ChannelID, input.Seq)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": channel})
}

func cursor(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	return value, err == nil && value >= 0
}

func decodeBody(w http.ResponseWriter, r *http.Request, value any) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Expected application/json")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(value)
	if err == nil {
		err = decoder.Decode(new(any))
		if errors.Is(err, io.EOF) {
			return true
		}
	}
	var oversize *http.MaxBytesError
	if errors.As(err, &oversize) {
		writeError(w, http.StatusRequestEntityTooLarge, "Request is too large")
	} else {
		writeError(w, http.StatusBadRequest, "Invalid JSON request")
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": message})
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, "Request is not valid")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "Channel or message not found")
	case errors.Is(err, store.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, "This operation is not available yet")
	default:
		s.logger.Error("database request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Could not complete the request")
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("since")
	}
	after, ok := cursor(raw)
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid event cursor")
		return
	}
	sequence, err := s.store.Sequence(r.Context(), store.OperatorID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	writeFrame := func(frame string) bool {
		if err := controller.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		if _, err := io.WriteString(w, frame); err != nil {
			return false
		}
		return controller.Flush() == nil
	}
	if after > sequence {
		writeFrame("event: resync\ndata: {}\n\n")
		return
	}
	if !writeFrame(": connected\n\n") {
		return
	}
	// Clear activity left by a preceding connection or the bootstrap snapshot.
	if !writeFrame("event: activity\ndata: {\"channelId\":\"\",\"text\":\"\"}\n\n") {
		return
	}
	sentActivity := map[string]string{}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		changed := s.store.EventsChanged()
		active, activityChanged, err := s.store.VisibleActivity(r.Context(), store.OperatorID)
		if err != nil {
			return
		}
		for id, text := range sentActivity {
			if _, ok := active[id]; !ok && text != "" {
				active[id] = ""
			}
		}
		for id, text := range active {
			if sentActivity[id] == text {
				continue
			}
			payload, err := json.Marshal(struct {
				ChannelID string `json:"channelId"`
				Text      string `json:"text"`
			}{id, text})
			if err != nil || !writeFrame("event: activity\ndata: "+string(payload)+"\n\n") {
				return
			}
			if text == "" {
				delete(sentActivity, id)
			} else {
				sentActivity[id] = text
			}
		}
		batch, err := s.store.Events(r.Context(), store.OperatorID, after, 200)
		if err != nil {
			if r.Context().Err() == nil {
				s.logger.Error("event stream read failed", "error", err)
			}
			return
		}
		if len(batch) == 0 && after < sequence {
			writeFrame("event: resync\ndata: {}\n\n")
			return
		}
		for _, event := range batch {
			if event.Seq != after+1 {
				writeFrame("event: resync\ndata: {}\n\n")
				return
			}
			if event.Type == "settings.updated" {
				var settings store.Settings
				if err := json.Unmarshal(event.Data, &settings); err != nil {
					return
				}
				s.applyRuntime(r.Context(), &settings)
				data, err := json.Marshal(settings)
				if err != nil {
					return
				}
				event.Data = data
			}
			if event.Type == "project.updated" {
				var project store.Project
				if err := json.Unmarshal(event.Data, &project); err != nil {
					return
				}
				s.applyLaunch(r.Context(), &project)
				data, err := json.Marshal(project)
				if err != nil {
					return
				}
				event.Data = data
			}
			frame := "id: " + strconv.FormatInt(event.Seq, 10) + "\nevent: " + event.Type + "\ndata: " + string(event.Data) + "\n\n"
			if !writeFrame(frame) {
				return
			}
			after = event.Seq
		}
		if len(batch) == 200 {
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-activityChanged:
		case <-heartbeat.C:
			if !writeFrame(": keepalive\n\n") {
				return
			}
		}
	}
}
