package server

import (
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestBrowserSessionSurvivesRestartWithoutReusingBootstrap(t *testing.T) {
	file := filepath.Join(t.TempDir(), "restart.sqlite")
	open := func() (*store.Store, *Server) {
		t.Helper()
		database, err := store.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		server, err := New(database, "127.0.0.1:47800", fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return database, server
	}
	do := func(server *Server, method, endpoint, token string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1:47800"+endpoint, nil)
		if method == http.MethodPost {
			req.Header.Set("Origin", "http://127.0.0.1:47800")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		server.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s => %d, want %d", method, endpoint, out.Code, status)
		}
		return out
	}
	db, server := open()
	token := strings.TrimPrefix(launchURL(t, server).Fragment, "t=")
	first := do(server, "POST", "/api/session", token, nil, 200).Result().Cookies()[0]
	if !first.HttpOnly || first.SameSite != http.SameSiteStrictMode || first.Path != "/api" || first.MaxAge != 0 || !first.Expires.IsZero() {
		t.Fatal("browser session cookie scope changed")
	}
	db.Close()
	db, server = open()
	defer db.Close()
	do(server, "GET", "/api/snapshot", "", first, 200)
	do(server, "POST", "/api/session", token, nil, 401)
	next := strings.TrimPrefix(launchURL(t, server).Fragment, "t=")
	if len(do(server, "POST", "/api/session", next, first, 200).Result().Cookies()) != 0 {
		t.Fatal("valid session was rotated")
	}
	next = strings.TrimPrefix(launchURL(t, server).Fragment, "t=")
	second := do(server, "POST", "/api/session", next, nil, 200).Result().Cookies()[0]
	if second.Value == first.Value {
		t.Fatal("independent exchanges shared a cookie")
	}
	do(server, "GET", "/api/snapshot", "", first, 200)
	do(server, "GET", "/api/snapshot", "", second, 200)
	expired := &http.Cookie{Name: sessionCookie, Value: strings.Repeat("a", 64)}
	if err := db.SaveBrowserSession(t.Context(), sha256.Sum256([]byte(expired.Value)), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	do(server, "GET", "/api/snapshot", "", expired, 401)
	do(server, "GET", "/api/snapshot", "", &http.Cookie{Name: sessionCookie, Value: strings.Repeat("z", 64)}, 401)
}
