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
	"maps"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/debug"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
)

const (
	sessionCookie = "agentchat_session"
	bootstrapTTL  = 2 * time.Minute
)

// Config is what the server serves. Every field is set before serving.
type Config struct {
	Store *store.Store
	// Host is the listener's address; the browser origin is http://Host.
	Host   string
	Assets fs.FS
	Logger *slog.Logger
	// StartPort is the preferred port tried at binding. A pending
	// preference save does not alter it.
	StartPort int
	Updates   UpdateChecker
	Launches  LaunchController
	MCPOAuth  *MCPOAuth
	MCPProxy  http.Handler
	// RuntimeView is a read-only snapshot of observed process state;
	// UsageView the cheap usage projection the event stream sends.
	RuntimeView     func(context.Context) store.RuntimeView
	UsageView       func(context.Context) []store.ProviderUsage
	SettingsChanged func(context.Context, store.SettingsPatch, store.Settings) error
	Skills          *skills.Library

	// Set when agent runs started. Without them the chat stays usable and
	// AgentProblem says why work is paused.
	SubmitProjectInput func(context.Context, store.Message) error
	Reacted            func(ctx context.Context, on store.Message, emoji string)
	RulesChanged       func(ctx context.Context, channelID, news string)
	RemoveProject      func(context.Context, string) error
	// UpdateFolder brings the finished work into the project's folder, and
	// FolderBehind counts what isn't in there yet.
	UpdateFolder func(ctx context.Context, projectID string, anyway bool, seen []string) (store.FolderUpdate, error)
	FolderBehind func(projectID string) int
	// OpenFolder shows a folder on the operator's screen.
	OpenFolder func(context.Context, string) error
	// Quit ends the app.
	Quit func()
	// InspectFolder returns a project member's canonical repository root
	// and its Git common directory.
	InspectFolder func(context.Context, string) (string, string, error)
	AgentProblem  string
}

type Server struct {
	Config
	ActivePort      int
	projectLaunchMu sync.Mutex
	origin          string
	assets          http.Handler
	api             *http.ServeMux

	mu        sync.Mutex
	bootstrap map[string]time.Time
}

func New(cfg Config) *Server {
	_, portText, _ := net.SplitHostPort(cfg.Host)
	activePort, _ := strconv.Atoi(portText)
	s := &Server{
		Config: cfg, ActivePort: activePort, origin: "http://" + cfg.Host,
		assets: http.FileServer(http.FS(cfg.Assets)), bootstrap: make(map[string]time.Time),
	}
	s.api = s.routes()
	return s
}

func (s *Server) applyRuntime(ctx context.Context, settings *store.Settings) []store.ProviderUsage {
	settings.ActivePort, settings.StartPort = s.ActivePort, s.StartPort
	settings.AppVersion, settings.AppCommit = AppVersion()
	view := s.RuntimeView(ctx)
	if view.Providers != nil {
		settings.Providers = view.Providers
	}
	settings.Storage = view.Storage
	settings.Profiles = costprofile.Profiles(settings.Profiles, settings.Providers)
	return view.Usage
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
	maps.DeleteFunc(s.bootstrap, func(_ string, expiry time.Time) bool { return !expiry.After(now) })
	s.bootstrap[token] = now.Add(bootstrapTTL)
	return s.origin + "/#t=" + token, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if r.URL.Path == MCPProxyPath {
		s.MCPProxy.ServeHTTP(w, r)
		return
	}
	if r.Host != s.Host || !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "Request origin is not allowed")
		return
	}
	if r.URL.Path != "/api" && !strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "Method is not allowed")
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:")
		s.assets.ServeHTTP(w, r)
		return
	}
	if _, pattern := s.api.Handler(r); pattern == "" {
		// The mux's own 404 and 405, in the API's JSON shape.
		w = jsonErrors{w}
	}
	s.api.ServeHTTP(w, r)
}

// routes maps each API endpoint to its handler. Only the session start and
// the OAuth callback answer a browser without a session.
func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/session", s.startSession)
	mux.HandleFunc("GET "+oauthCallbackPath, s.mcpOAuthCallback)
	handlers := map[string]http.HandlerFunc{
		"GET /api/snapshot":                   s.snapshot,
		"GET /api/events":                     s.events,
		"GET /api/messages":                   s.messages,
		"GET /api/messages/{id}/collection":   s.collection,
		"POST /api/messages/{id}/folder":      s.openFolder,
		"GET /api/search":                     s.search,
		"GET /api/folders":                    s.folders,
		"GET /api/update":                     func(w http.ResponseWriter, r *http.Request) { s.updateStatus(w, r, false) },
		"POST /api/quit":                      s.quit,
		"POST /api/update/check":              func(w http.ResponseWriter, r *http.Request) { s.updateStatus(w, r, true) },
		"POST /api/send":                      jsonRoute(s, s.send),
		"POST /api/answer":                    jsonRoute(s, s.answer),
		"POST /api/control":                   jsonRoute(s, s.control),
		"POST /api/edit":                      s.messageMenu(s.editMessage),
		"POST /api/delete":                    s.messageMenu(s.deleteMessage),
		"POST /api/react":                     s.messageMenu(s.reactMessage),
		"POST /api/pin":                       s.messageMenu(s.pinMessage),
		"POST /api/project/rule":              jsonRoute(s, s.projectRule),
		"POST /api/unread":                    jsonRoute(s, s.unread),
		"POST /api/launch":                    s.launch,
		"POST /api/launch/stop":               s.launch,
		"POST /api/settings":                  s.settings,
		"GET /api/mcp/servers":                s.mcpServers,
		"POST /api/mcp/servers":               s.saveMCPServers,
		"POST /api/mcp/servers/signin":        s.mcpOAuthSignIn,
		"GET /api/mcp/servers/signin/status":  s.mcpDeviceStatus,
		"POST /api/mcp/servers/signin/cancel": s.mcpDeviceCancel,
		"POST /api/mcp/servers/remove":        jsonRoute(s, s.removeMCPServer),
		"POST /api/project":                   s.projectPreferences,
		"POST /api/project/remove":            s.projectRemove,
		"POST /api/project/folder":            s.projectFolder,
		"POST /api/project/folders":           s.projectFolders,
		"POST /api/project/folders/remove":    s.projectFolders,
		"POST /api/inbox":                     jsonRoute(s, s.inbox),
		"POST /api/read":                      jsonRoute(s, s.read),
		"GET /api/skills":                     s.skillLibrary,
		"GET /api/skills/local-imports":       s.skillLocalImports,
		"POST /api/skills/state":              jsonRoute(s, s.skillState),
		"POST /api/skills/import":             jsonRoute(s, s.importSkills),
		"POST /api/skills/upload":             s.uploadSkill,
		"GET /api/skills/files":               s.skillFiles,
		"GET /api/attachments":                s.listAttachments,
		"POST /api/attachments":               s.uploadAttachment,
		"GET /api/attachments/{id}":           s.attachment,
	}
	if debug.On { // what the page reports of itself
		handlers["POST /api/debug"] = jsonRoute(s, func(_ context.Context, page map[string]any) (any, error) {
			slog.Debug("page", "says", page)
			return struct{}{}, nil
		})
	}
	for pattern, handle := range handlers {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.authenticated(r) {
				writeError(w, http.StatusUnauthorized, "Open Slop Machine from its launch URL")
				return
			}
			handle(w, r)
		})
	}
	return mux
}

func (s *Server) quit(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.Quit()
}

// jsonErrors turns the mux's plain-text 404 and 405 into API errors.
type jsonErrors struct{ http.ResponseWriter }

func (w jsonErrors) WriteHeader(status int) {
	message := "Endpoint is not available"
	if status == http.StatusMethodNotAllowed {
		message = "Method is not allowed"
	}
	writeError(w.ResponseWriter, status, message)
}

func (jsonErrors) Write(data []byte) (int, error) { return len(data), nil }

// jsonRoute decodes the request body into In, runs handle and answers with
// its result, or with the store error it returns.
func jsonRoute[In any](s *Server, handle func(context.Context, In) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input In
		if !decodeBody(w, r, &input) {
			return
		}
		out, err := handle(r.Context(), input)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// page reads a list's before cursor and limit. The store checks the limit.
func page(r *http.Request, limit int) (int64, int, bool) {
	values := r.URL.Query()
	before, ok := cursor(values.Get("before"))
	if raw := values.Get("limit"); raw != "" && ok {
		var err error
		limit, err = strconv.Atoi(raw)
		ok = err == nil
	}
	return before, limit, ok
}

func (s *Server) originAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 0 {
		return len(origins) == 1 && origins[0] == s.origin
	}
	return r.Method == http.MethodGet || r.Method == http.MethodHead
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
		if err := s.Store.SaveBrowserSession(r.Context(), sha256.Sum256([]byte(value)), time.Now().Add(24*time.Hour)); err != nil {
			s.Logger.Error("could not save browser session", "error", err)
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
	if err != nil {
		return false
	}
	valid, err := s.Store.BrowserSessionMatches(r.Context(), sha256.Sum256([]byte(cookie.Value)), time.Now())
	return err == nil && valid
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.Store.Snapshot(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	snapshot.Usage = append(snapshot.Usage, s.applyRuntime(r.Context(), &snapshot.Settings)...)
	for i := range snapshot.Projects {
		s.applyLive(r.Context(), &snapshot.Projects[i])
	}
	writeJSON(w, http.StatusOK, struct {
		store.Snapshot
		AgentRuns    bool   `json:"agentRuns"`
		AgentProblem string `json:"agentProblem,omitempty"`
	}{snapshot, s.SubmitProjectInput != nil, s.AgentProblem})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	before, limit, ok := page(r, 200)
	if !ok {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	values := r.URL.Query()
	messages, err := s.Store.FilterMessages(r.Context(), values.Get("channel"), values.Get("threadOf"), values.Get("pinned") == "1", before, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages})
}

func (s *Server) send(ctx context.Context, input store.SendInput) (any, error) {
	return s.queued(ctx)(s.Store.Send(ctx, input))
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
	var refused skills.Refused
	switch {
	case errors.As(err, &refused):
		writeError(w, http.StatusBadRequest, refused.Error())
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, store.ErrButtonAnswerRequired):
		writeError(w, http.StatusBadRequest, "Press Allow or Deny on this card. To say something about it, write in the chat.")
	case errors.Is(err, costprofile.ErrProfileLeadRemoved):
		writeError(w, http.StatusBadRequest, "Switch the Lead model before removing it from the profile.")
	case errors.Is(err, store.ErrMCPCredentialsLocked):
		writeError(w, http.StatusServiceUnavailable, mcpCredentialsLocked)
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, "Request is not valid")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "Channel or message not found")
	case errors.Is(err, store.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, "This operation is not available yet")
	default:
		s.Logger.Error("database request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Could not complete the request")
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	s.streamEvents(w, r, heartbeat.C)
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, heartbeat <-chan time.Time) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("since")
	}
	after, ok := cursor(raw)
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid event cursor")
		return
	}
	sequence, err := s.Store.Sequence(r.Context())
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
	sentActivity := map[string]store.Activity{}
	var sentUsage string
	writeUsage := func() bool {
		usage := s.UsageView(r.Context())
		if usage == nil {
			usage = []store.ProviderUsage{}
		}
		payload, err := json.Marshal(struct {
			Usage []store.ProviderUsage `json:"usage"`
		}{usage})
		if err != nil {
			return false
		}
		if data := string(payload); data != sentUsage {
			if !writeFrame("event: usage\ndata: " + data + "\n\n") {
				return false
			}
			sentUsage = data
		}
		return true
	}
	if !writeUsage() {
		return
	}
	for {
		changed := s.Store.EventsChanged()
		active, activityChanged, err := s.Store.VisibleActivity(r.Context())
		if err != nil {
			return
		}
		for id := range sentActivity {
			if _, ok := active[id]; !ok {
				active[id] = store.Activity{}
			}
		}
		for id, activity := range active {
			if sentActivity[id] == activity {
				continue
			}
			payload, err := json.Marshal(struct {
				ChannelID string `json:"channelId"`
				store.Activity
			}{id, activity})
			if err != nil || !writeFrame("event: activity\ndata: "+string(payload)+"\n\n") {
				return
			}
			if activity.Text == "" {
				delete(sentActivity, id)
			} else {
				sentActivity[id] = activity
			}
		}
		batch, err := s.Store.Events(r.Context(), after, 200)
		if err != nil {
			if r.Context().Err() == nil {
				s.Logger.Error("event stream read failed", "error", err)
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
			var err error
			switch event.Type {
			case "settings.updated":
				event.Data, err = reshape(event.Data, func(settings *store.Settings) { s.applyRuntime(r.Context(), settings) })
			case "project.updated":
				event.Data, err = reshape(event.Data, func(project *store.Project) { s.applyLive(r.Context(), project) })
			}
			if err != nil {
				return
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
		case <-heartbeat:
			if !writeUsage() || !writeFrame("event: keepalive\ndata: {}\n\n") {
				return
			}
		}
	}
}

// reshape decodes an event's data, adjusts it for the browser and encodes it again.
func reshape[T any](data json.RawMessage, adjust func(*T)) (json.RawMessage, error) {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	adjust(&value)
	return json.Marshal(value)
}
